package main

// 客户端加密：上传前在本机用 XChaCha20-Poly1305 加密文件内容，下载后解密，三路合并仍在明文上进行。
// 文件名、目录名和空间索引不加密。
//
// 远端根目录下的 .arcmd-sync/encryption.json 保存盐、Argon2id 参数和口令校验值。
// 所有设备凭同一个口令从它派生出同一把密钥。
//
// 插件跑在带超时中断检查的 WASM 里：软件实现的 AES-GCM 只有约 3.5 MB/s，
// XChaCha20-Poly1305 约 59 MB/s，所以用后者。派生出的密钥缓存在本机插件状态里
// （本机本来就存着明文笔记和口令文件），不必每次同步都重算。

import (
	"bytes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	e2eKeyFilePath    = ".arcmd-sync/encryption.json"
	e2eMagic          = "ARCE2E\x01" // 文件头：标识 + 格式版本
	e2eCheckPlain     = "arcmd-e2e-check"
	e2eKDFName        = "argon2id"
	e2eTime           = 3
	e2eMemoryKiB      = 64 << 10
	e2eMinMemoryKiB   = 16 << 10
	e2eMaxMemoryKiB   = 128 << 10 // 插件内存上限 256 MiB
	e2eKeyCachePrefix = "e2ekey_"
	e2eSecretFieldID  = "encryptionPassphrase"
	e2eSettingEnabled = "encrypt"
)

// percentStandIn 代替远端名字里的 %：有些 WebDAV 服务器对含 % 的
// 路径返回 301，文件传不上去。取私用区字符，正常的文件名里不会出现。
const percentStandIn = "\ue025"

func remoteName(s string) string { return strings.ReplaceAll(s, "%", percentStandIn) }
func localName(s string) string  { return strings.ReplaceAll(s, percentStandIn, "%") }

var errDecrypt = errors.New("解密失败：文件损坏、被改动过，或不是用当前口令加密的")

type e2eKeyFile struct {
	Version   int    `json:"version"`
	KDF       string `json:"kdf"`
	Time      uint32 `json:"time"`
	MemoryKiB uint32 `json:"memoryKiB"`
	Salt      []byte `json:"salt"`
	Check     []byte `json:"check"` // nonce + 已知明文的密文，用来验证口令
}

// encryptedBackend 包在任意 RemoteBackend 外面，只改变文件内容；
// 列目录、删除、空间索引原样交给内层。
type encryptedBackend struct {
	RemoteBackend
	aead  cipher.AEAD
	keyID string
}

// openBackend 按设置构造远端。initialize 为真时（正式同步）允许在空的远端目录写入加密信息。
func openBackend(cfg map[string]any, initialize bool) (RemoteBackend, error) {
	inner, err := backendFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	enabled := boolCfg(cfg, e2eSettingEnabled)
	passphrase := ""
	if enabled {
		passphrase, err = sdkGetSecret(e2eSecretFieldID)
		if err != nil {
			return nil, fmt.Errorf("读取加密口令失败: %w", err)
		}
	}
	return withEncryption(inner, enabled, passphrase, initialize)
}

// withEncryption 在碰任何文件之前核对“本机设置”和“远端状态”是否一致，不一致就整体中止：
// 宁可不同步，也不能让插件把看不懂的远端当成空的或把密文写进笔记。
func withEncryption(inner RemoteBackend, enabled bool, passphrase string, initialize bool) (RemoteBackend, error) {
	if enabled && passphrase == "" {
		return nil, errors.New("已开启“上传前加密”，请填写加密口令（或关闭加密）")
	}
	raw, _, err := inner.Get("", e2eKeyFilePath)
	if errors.Is(err, errRemoteNotFound) {
		if !enabled {
			return inner, nil
		}
		spaces, err := inner.ListSpaces()
		if err != nil {
			return nil, fmt.Errorf("检查远端目录失败: %w", err)
		}
		if len(spaces) > 0 {
			return nil, fmt.Errorf("远端目录里已有没有加密信息的数据（%s）。请换一个空目录，或关闭加密", strings.Join(spaces, "、"))
		}
		if !initialize {
			return inner, nil
		}
		if raw, err = createKeyFile(inner, passphrase); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, fmt.Errorf("读取远端加密信息失败: %w", err)
	}
	if !enabled {
		return nil, errors.New("远端目录是加密的：请开启“上传前加密”并填写口令")
	}
	return unlock(inner, raw, passphrase)
}

func createKeyFile(inner RemoteBackend, passphrase string) ([]byte, error) {
	kf := e2eKeyFile{Version: 1, KDF: e2eKDFName, Time: e2eTime, MemoryKiB: e2eMemoryKiB, Salt: make([]byte, 16)}
	if _, err := rand.Read(kf.Salt); err != nil {
		return nil, fmt.Errorf("生成随机盐失败: %w", err)
	}
	key := deriveKey(passphrase, kf)
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	if kf.Check, err = sealBytes(aead, nil, []byte(e2eCheckPlain)); err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(kf, "", "  ")
	if err != nil {
		return nil, err
	}
	if _, err := inner.Put("", e2eKeyFilePath, raw); err != nil {
		return nil, fmt.Errorf("写入远端加密信息失败: %w", err)
	}
	cacheKey(passphrase, kf, key)
	// 读回远端实际保存的内容：另一台设备可能同时初始化过。
	stored, _, err := inner.Get("", e2eKeyFilePath)
	if err != nil {
		return nil, fmt.Errorf("读回远端加密信息失败: %w", err)
	}
	return stored, nil
}

func unlock(inner RemoteBackend, raw []byte, passphrase string) (RemoteBackend, error) {
	var kf e2eKeyFile
	if err := json.Unmarshal(raw, &kf); err != nil {
		return nil, fmt.Errorf("远端加密信息无法解析: %w", err)
	}
	if kf.Version != 1 || kf.KDF != e2eKDFName {
		return nil, fmt.Errorf("远端加密信息的版本不支持（version=%d kdf=%q），请更新插件", kf.Version, kf.KDF)
	}
	if kf.Time < 1 || kf.Time > 10 || kf.MemoryKiB < e2eMinMemoryKiB || kf.MemoryKiB > e2eMaxMemoryKiB || len(kf.Salt) < 16 {
		return nil, errors.New("远端加密信息的参数异常，已中止")
	}
	key, cached := cachedKey(passphrase, kf)
	if !cached {
		key = deriveKey(passphrase, kf)
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	check, err := openBytes(aead, kf.Check)
	if err != nil || string(check) != e2eCheckPlain {
		return nil, errors.New("加密口令不正确，已中止，本地和远端都没有改动")
	}
	if !cached {
		cacheKey(passphrase, kf, key)
	}
	sum := sha256.Sum256(kf.Salt)
	return &encryptedBackend{RemoteBackend: inner, aead: aead, keyID: hex.EncodeToString(sum[:8])}, nil
}

func deriveKey(passphrase string, kf e2eKeyFile) []byte {
	return argon2.IDKey([]byte(passphrase), kf.Salt, kf.Time, kf.MemoryKiB, 1, chacha20poly1305.KeySize)
}

// keyCacheName 随口令、盐和参数变化：口令一改就找不到缓存，会重新派生并校验。
func keyCacheName(passphrase string, kf e2eKeyFile) string {
	id := fmt.Sprintf("%x\x00%d\x00%d\x00%s", kf.Salt, kf.Time, kf.MemoryKiB, passphrase)
	return e2eKeyCachePrefix + sha256HexBytes([]byte(id)) + ".bin"
}

// 缓存只是省时间，读写失败一律忽略。
func cachedKey(passphrase string, kf e2eKeyFile) ([]byte, bool) {
	key, err := sdkGetState(keyCacheName(passphrase, kf))
	return key, err == nil && len(key) == chacha20poly1305.KeySize
}

func cacheKey(passphrase string, kf e2eKeyFile, key []byte) {
	_ = sdkSetState(keyCacheName(passphrase, kf), key)
}

// sealBytes 把随机 nonce 和密文依次追加到 dst 后面。
func sealBytes(aead cipher.AEAD, dst, plain []byte) ([]byte, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("生成随机数失败: %w", err)
	}
	return aead.Seal(append(dst, nonce...), nonce, plain, []byte(e2eMagic)), nil
}

func openBytes(aead cipher.AEAD, data []byte) ([]byte, error) {
	n := aead.NonceSize()
	if len(data) < n+aead.Overhead() {
		return nil, errDecrypt
	}
	plain, err := aead.Open([]byte{}, data[:n], data[n:], []byte(e2eMagic))
	if err != nil {
		return nil, errDecrypt
	}
	return plain, nil
}

func (b *encryptedBackend) seal(data []byte) ([]byte, error) {
	return sealBytes(b.aead, []byte(e2eMagic), data)
}

func (b *encryptedBackend) open(data []byte) ([]byte, error) {
	if !bytes.HasPrefix(data, []byte(e2eMagic)) {
		return nil, fmt.Errorf("%w（缺少加密文件头）", errDecrypt)
	}
	return openBytes(b.aead, data[len(e2eMagic):])
}

// plainPath 是插件自己的元数据，不加密。
func plainPath(prefix, rel string) bool {
	return prefix == "" && (rel == remoteSpacesIndexPath || rel == e2eKeyFilePath)
}

func (b *encryptedBackend) Name() string { return b.RemoteBackend.Name() + "（加密）" }

// TargetID 带上密钥标识：换了密钥就按“新的远端”建立同步基线，
// 云端目录被清空重建时只会重新上传，不会把本地文件当作远端已删除。
func (b *encryptedBackend) TargetID(prefix string) string {
	id := b.RemoteBackend.TargetID(prefix)
	if id == "" {
		return ""
	}
	return id + "\x00e2e:" + b.keyID
}

// 以下几个方法里，进出插件其余部分的永远是本地名字，只有交给内层远端的才换过 %。

func (b *encryptedBackend) ListSpaces() ([]string, error) {
	spaces, err := b.RemoteBackend.ListSpaces()
	for i := range spaces {
		spaces[i] = localName(spaces[i])
	}
	return spaces, err
}

func (b *encryptedBackend) List(prefix string) ([]RemoteObject, error) {
	objects, err := b.RemoteBackend.List(remoteName(prefix))
	for i := range objects {
		objects[i].Path = localName(objects[i].Path)
	}
	return objects, err
}

func (b *encryptedBackend) Delete(prefix, rel string) error {
	return b.RemoteBackend.Delete(remoteName(prefix), remoteName(rel))
}

func (b *encryptedBackend) Get(prefix, rel string) ([]byte, RemoteObject, error) {
	data, meta, err := b.RemoteBackend.Get(remoteName(prefix), remoteName(rel))
	meta.Path = localName(meta.Path)
	if err != nil || plainPath(prefix, rel) {
		return data, meta, err
	}
	plain, err := b.open(data)
	if err != nil {
		return nil, meta, fmt.Errorf("%s: %w", rel, err)
	}
	return plain, meta, nil
}

func (b *encryptedBackend) Put(prefix, rel string, data []byte) (RemoteObject, error) {
	if !plainPath(prefix, rel) {
		var err error
		if data, err = b.seal(data); err != nil {
			return RemoteObject{}, err
		}
	}
	meta, err := b.RemoteBackend.Put(remoteName(prefix), remoteName(rel), data)
	meta.Path = localName(meta.Path)
	return meta, err
}

func (b *encryptedBackend) GetBatch(prefix string, rels []string) ([]RemoteGetResult, error) {
	named := make([]string, len(rels))
	for i, rel := range rels {
		named[i] = remoteName(rel)
	}
	results, err := batchGet(b.RemoteBackend, remoteName(prefix), named)
	if err != nil {
		return nil, err
	}
	for i := range results {
		results[i].Meta.Path = localName(results[i].Meta.Path)
		if results[i].Err != nil || i >= len(rels) || plainPath(prefix, rels[i]) {
			continue
		}
		plain, err := b.open(results[i].Data)
		if err != nil {
			results[i].Data, results[i].Err = nil, fmt.Errorf("%s: %w", rels[i], err)
			continue
		}
		results[i].Data = plain
	}
	return results, nil
}

func (b *encryptedBackend) PutBatch(prefix string, items []RemotePutItem) ([]RemotePutResult, error) {
	sealed := make([]RemotePutItem, len(items))
	for i, it := range items {
		if !plainPath(prefix, it.Rel) {
			var err error
			if it.Data, err = b.seal(it.Data); err != nil {
				return nil, err
			}
		}
		it.Rel = remoteName(it.Rel)
		sealed[i] = it
	}
	results, err := batchPut(b.RemoteBackend, remoteName(prefix), sealed)
	for i := range results {
		results[i].Meta.Path = localName(results[i].Meta.Path)
	}
	return results, err
}
