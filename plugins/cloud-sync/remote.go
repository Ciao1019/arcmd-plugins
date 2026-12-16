package main

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
)

var errIndexChanged = errors.New("其他设备正在更新远端空间索引，请重试")

var errRemoteNotFound = errors.New("remote object not found")

// RemoteObject describes one file on the remote S3 or WebDAV storage.
type RemoteObject struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	ETag        string `json:"etag,omitempty"`
	RawETag     string `json:"-"`
	ModTimeUnix int64  `json:"modTimeUnix,omitempty"`
}

// RemotePutItem is one upload item in a batch PutBatch call.
type RemotePutItem struct {
	Rel  string
	Data []byte
}

// RemoteGetResult holds one result from GetBatch.
type RemoteGetResult struct {
	Data []byte
	Meta RemoteObject
	Err  error
}

// RemotePutResult holds one result from PutBatch.
type RemotePutResult struct {
	Meta RemoteObject
	Err  error
}

// RemoteBackend abstracts S3 and WebDAV operations under a Space prefix.
type RemoteBackend interface {
	Name() string
	TargetID(prefix string) string
	Test() error
	ListSpaces() ([]string, error)
	// PutSpacesIndex creates the index if previous is nil, or replaces that revision.
	PutSpacesIndex(data []byte, previous *indexRevision) error
	List(prefix string) ([]RemoteObject, error)
	Get(prefix, rel string) ([]byte, RemoteObject, error)
	Put(prefix, rel string, data []byte) (RemoteObject, error)
	Delete(prefix, rel string) error
}

type indexRevision struct {
	etag        string
	rawETag     string
	contentHash string
}

func (r *indexRevision) strongETag() bool {
	return r != nil && r.etag != "" && !isWeakETag(r.etag)
}

func (r *indexRevision) ifMatchValue() string {
	if !r.strongETag() {
		return ""
	}
	if raw := strings.TrimSpace(r.rawETag); raw != "" && !isWeakETag(cleanETag(raw)) {
		return raw
	}
	return `"` + r.etag + `"`
}

func (r *indexRevision) alternateIfMatchValue(used string) string {
	if !r.strongETag() {
		return ""
	}
	quoted := `"` + r.etag + `"`
	unquoted := r.etag
	if used == quoted && unquoted != used {
		return unquoted
	}
	if used == unquoted && quoted != used {
		return quoted
	}
	return ""
}

func indexPutHeaders(previous *indexRevision) (map[string]string, error) {
	headers := map[string]string{"Content-Type": mimeForPath(remoteSpacesIndexPath)}
	if previous == nil {
		headers["If-None-Match"] = "*"
	} else if ifMatch := previous.ifMatchValue(); ifMatch != "" {
		headers["If-Match"] = ifMatch
	} else {
		return nil, errors.New("远端未提供空间索引的强 ETag，无法安全更新")
	}
	return headers, nil
}

func indexPutResult(resp httpResponse, err error) error {
	if err != nil {
		return err
	}
	if resp.Status == http.StatusPreconditionFailed || resp.Status == http.StatusConflict {
		if summary := summarizeErrorBody(resp.Body); summary != "" {
			return fmt.Errorf("%w (HTTP %d: %s)", errIndexChanged, resp.Status, summary)
		}
		return fmt.Errorf("%w (HTTP %d)", errIndexChanged, resp.Status)
	}
	if resp.Status < 200 || resp.Status >= 300 {
		if summary := summarizeErrorBody(resp.Body); summary != "" {
			return fmt.Errorf("上传远端空间索引失败 (HTTP %d): %s", resp.Status, summary)
		}
		return fmt.Errorf("上传远端空间索引失败 (HTTP %d)", resp.Status)
	}
	return nil
}

// BatchRemoteBackend is optionally implemented by backends supporting concurrent batch transfers.
type BatchRemoteBackend interface {
	GetBatch(prefix string, rels []string) ([]RemoteGetResult, error)
	PutBatch(prefix string, items []RemotePutItem) ([]RemotePutResult, error)
}

func batchGet(backend RemoteBackend, prefix string, rels []string) ([]RemoteGetResult, error) {
	if b, ok := backend.(BatchRemoteBackend); ok {
		return b.GetBatch(prefix, rels)
	}
	out := make([]RemoteGetResult, len(rels))
	for i, rel := range rels {
		data, meta, err := backend.Get(prefix, rel)
		out[i] = RemoteGetResult{Data: data, Meta: meta, Err: err}
	}
	return out, nil
}

func batchPut(backend RemoteBackend, prefix string, items []RemotePutItem) ([]RemotePutResult, error) {
	if b, ok := backend.(BatchRemoteBackend); ok {
		return b.PutBatch(prefix, items)
	}
	out := make([]RemotePutResult, len(items))
	for i, it := range items {
		meta, err := backend.Put(prefix, it.Rel, it.Data)
		out[i] = RemotePutResult{Meta: meta, Err: err}
	}
	return out, nil
}

func cleanETag(v string) string {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, `W/"`) || strings.HasPrefix(v, `w/"`) {
		return "W/" + v[2:]
	}
	return strings.Trim(v, `"`)
}

func isWeakETag(tag string) bool { return strings.HasPrefix(tag, `W/"`) }

// File baselines compare the opaque value, including baselines written by
// versions that discarded W/. Conditional index writes require a strong tag.
func etagValue(tag string) string {
	if isWeakETag(tag) {
		return strings.Trim(tag[2:], `"`)
	}
	return tag
}

func mimeForPath(rel string) string {
	low := strings.ToLower(rel)
	if strings.HasSuffix(low, ".excalidraw.svg") {
		return "image/svg+xml"
	}
	switch strings.ToLower(path.Ext(low)) {
	case ".md", ".markdown", ".mdx":
		return "text/markdown; charset=utf-8"
	case ".arcmd", ".excalidraw", ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".pdf":
		return "application/pdf"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".epub":
		return "application/epub+zip"
	case ".mdz":
		return "application/zip"
	case ".txt":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

func joinSlash(parts ...string) string {
	var clean []string
	for _, p := range parts {
		p = strings.Trim(p, "/")
		if p != "" {
			clean = append(clean, p)
		}
	}
	return strings.Join(clean, "/")
}

func summarizeErrorBody(body []byte) string {
	text := strings.Join(strings.Fields(string(body)), " ")
	if text == "" {
		return ""
	}
	const maxRunes = 120
	runes := []rune(text)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "..."
	}
	return text
}
