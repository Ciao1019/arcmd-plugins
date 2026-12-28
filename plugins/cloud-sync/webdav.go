package main

import (
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

type webdavClient struct {
	accountID     string
	baseURL       *url.URL
	authHeader    string
	root          string
	allowInsecure bool
	knownDirs     map[string]bool
	now           func() time.Time
	sleep         func(time.Duration)
}

func newWebDAVClient(rawURL, username, password, root string, allowInsecure bool) (*webdavClient, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, errors.New("请填写 WebDAV 服务器地址")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return nil, fmt.Errorf("无效的 WebDAV 地址: %q", rawURL)
	}
	u.Path = strings.TrimRight(path.Clean("/"+u.Path), "/")
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""

	var auth string
	if username != "" || password != "" {
		auth = "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
	}
	return &webdavClient{
		accountID:     sha256HexBytes([]byte(username)),
		baseURL:       u,
		authHeader:    auth,
		root:          strings.Trim(path.Clean("/"+root), "/"),
		allowInsecure: allowInsecure,
		knownDirs:     map[string]bool{},
		now:           time.Now,
		sleep:         time.Sleep,
	}, nil
}

func (c *webdavClient) Name() string { return "WebDAV" }

// A WebDAV URL can expose a different home directory to each account.
// Include the account in every persisted target without storing credentials.
func (c *webdavClient) TargetID(prefix string) string {
	return c.legacyTargetID(prefix) + "\x00" + c.accountID
}

func (c *webdavClient) legacyTargetID(prefix string) string {
	return fmt.Sprintf("webdav|%s://%s%s|%s",
		strings.ToLower(c.baseURL.Scheme),
		strings.ToLower(c.baseURL.Host),
		strings.TrimRight(c.baseURL.Path, "/"),
		joinSlash(c.root, prefix),
	)
}

func (c *webdavClient) request(method, target string, headers map[string]string, body []byte) httpBatchRequest {
	out := make(map[string]string, len(headers)+2)
	if c.authHeader != "" {
		out["Authorization"] = c.authHeader
	}
	if method == http.MethodGet {
		out["Accept-Encoding"] = "identity"
	}
	for k, v := range headers {
		out[k] = v
	}
	return httpBatchRequest{Method: method, URL: target, Headers: out, Body: body, AllowInsecureHTTP: c.allowInsecure, NoRedirect: true}
}

const (
	davBatchChunkSize = 3
	davMaxRetryDelay  = 15 * time.Second
	davMinRetryDelay  = 500 * time.Millisecond
)

var davRetryBackoffs = [...]time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}

func isRetryableDAVStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
}

func (c *webdavClient) retryDelay(resp httpResponse, attempt int) time.Duration {
	if ra := strings.TrimSpace(headerIgnoreCase(resp.Headers, "Retry-After")); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil {
			d := time.Duration(secs) * time.Second
			if d < davMinRetryDelay {
				return davMinRetryDelay
			}
			if d > davMaxRetryDelay {
				return davMaxRetryDelay
			}
			return d
		}
		if t, err := http.ParseTime(ra); err == nil {
			d := t.Sub(c.now())
			if d < davMinRetryDelay {
				return davMinRetryDelay
			}
			if d > davMaxRetryDelay {
				return davMaxRetryDelay
			}
			return d
		}
	}
	if attempt >= 0 && attempt < len(davRetryBackoffs) {
		return davRetryBackoffs[attempt]
	}
	return davRetryBackoffs[len(davRetryBackoffs)-1]
}

func (c *webdavClient) do(method, target string, headers map[string]string, body []byte) (httpResponse, error) {
	return c.doRequest(c.request(method, target, headers, body))
}

func (c *webdavClient) doRequest(req httpBatchRequest) (httpResponse, error) {
	resp, err := sdkDoHTTP(req)
	for attempt := 0; err == nil && isRetryableDAVStatus(resp.Status) && attempt < len(davRetryBackoffs); attempt++ {
		if c.sleep != nil {
			c.sleep(c.retryDelay(resp, attempt))
		}
		resp, err = sdkDoHTTP(req)
	}
	return resp, err
}

const davMaxRedirects = 5

func isDAVRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// Some DAV servers return a short-lived signed download URL for GET only.
// Always inspect redirects ourselves, including the first response in a batch.
func (c *webdavClient) doGet(target string, headers map[string]string) (httpResponse, error) {
	req := c.request(http.MethodGet, target, headers, nil)
	resp, err := c.doRequest(req)
	if err != nil {
		return httpResponse{}, err
	}
	return c.followGetRedirects(req, resp)
}

func (c *webdavClient) followGetRedirects(req httpBatchRequest, resp httpResponse) (httpResponse, error) {
	if !isDAVRedirect(resp.Status) {
		return resp, nil
	}
	cur, err := url.Parse(req.URL)
	if err != nil {
		return httpResponse{}, errors.New("无效的 WebDAV 下载地址")
	}
	for hop := 0; isDAVRedirect(resp.Status); hop++ {
		if hop >= davMaxRedirects {
			return httpResponse{}, errors.New("WebDAV 下载重定向次数过多")
		}
		location := strings.TrimSpace(headerIgnoreCase(resp.Headers, "Location"))
		next, err := cur.Parse(location)
		if location == "" || err != nil || next.Hostname() == "" || next.User != nil || next.Opaque != "" {
			return httpResponse{}, errors.New("无效的 WebDAV 下载重定向地址")
		}
		if next.Scheme != cur.Scheme || !strings.EqualFold(next.Host, cur.Host) {
			if next.Scheme != "https" {
				return httpResponse{}, errors.New("WebDAV 拒绝不安全的跨源下载重定向")
			}
			// Never reattach credentials or DAV preconditions, even if a later
			// hop returns to the original server.
			req.Headers = map[string]string{"Accept-Encoding": "identity"}
		}
		cur = next
		req.URL = cur.String()
		resp, err = c.doRequest(req)
		if err != nil {
			// The host's transport error can include the signed URL.
			return httpResponse{}, errors.New("WebDAV 重定向下载失败，请检查网络或直链有效期")
		}
	}
	if resp.Status != http.StatusOK {
		// A missing or expired CDN link does not mean the DAV index is absent.
		return httpResponse{}, fmt.Errorf("WebDAV 重定向下载失败 (HTTP %d)", resp.Status)
	}
	// Use validators from the DAV listing or PROPFIND for the original file.
	// The download target can have an unrelated ETag and timestamp.
	resp.Headers = map[string]string{"Content-Encoding": headerIgnoreCase(resp.Headers, "Content-Encoding")}
	return resp, nil
}

func (c *webdavClient) urlFor(parts ...string) string {
	basePath := strings.TrimRight(c.baseURL.Path, "/")
	var segs []string
	if basePath != "" {
		for _, s := range strings.Split(strings.TrimLeft(basePath, "/"), "/") {
			if s != "" {
				segs = append(segs, url.PathEscape(s))
			}
		}
	}
	for _, p := range parts {
		p = strings.Trim(p, "/")
		if p == "" {
			continue
		}
		for _, s := range strings.Split(p, "/") {
			if s != "" {
				segs = append(segs, url.PathEscape(s))
			}
		}
	}
	fullPath := "/" + strings.Join(segs, "/")
	return c.baseURL.Scheme + "://" + c.baseURL.Host + fullPath
}

const propfindBody = `<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:">
  <D:prop>
    <D:resourcetype/>
    <D:getcontentlength/>
    <D:getlastmodified/>
    <D:getetag/>
  </D:prop>
</D:propfind>`

func (c *webdavClient) Test() error {
	target := c.urlFor("")
	if !strings.HasSuffix(target, "/") {
		target += "/"
	}
	resp, err := c.do("PROPFIND", target, map[string]string{
		"Depth":        "0",
		"Content-Type": "application/xml; charset=utf-8",
	}, []byte(propfindBody))
	if err != nil {
		return err
	}
	if resp.Status == http.StatusUnauthorized || resp.Status == http.StatusForbidden {
		return davStatusError("WebDAV 认证失败，请检查用户名与应用密码", resp)
	}
	if resp.Status != http.StatusMultiStatus && resp.Status != http.StatusOK {
		return davStatusError("WebDAV 连接失败", resp)
	}
	var ms davMultistatus
	if err := xml.Unmarshal(resp.Body, &ms); err != nil {
		return fmt.Errorf("解析 WebDAV 连接响应失败: %w", err)
	}
	return nil
}

type davMultistatus struct {
	XMLName   xml.Name      `xml:"multistatus"`
	Responses []davResponse `xml:"response"`
}

type davResponse struct {
	Href      string        `xml:"href"`
	Propstats []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Prop   davProp `xml:"prop"`
	Status string  `xml:"status"`
}

type davProp struct {
	ResourceType struct {
		Collection *struct{} `xml:"collection"`
	} `xml:"resourcetype"`
	ContentLength string `xml:"getcontentlength"`
	LastModified  string `xml:"getlastmodified"`
	ETag          string `xml:"getetag"`
}

func (c *webdavClient) ListSpaces() ([]string, error) {
	spaceDecodedPrefix := strings.TrimRight(c.baseURL.Path, "/")
	if c.root != "" {
		spaceDecodedPrefix += "/" + c.root
	}
	spaceDecodedPrefix = strings.TrimRight(spaceDecodedPrefix, "/")

	reqURL := c.urlFor(c.root)
	if !strings.HasSuffix(reqURL, "/") {
		reqURL += "/"
	}
	resp, err := c.do("PROPFIND", reqURL, map[string]string{
		"Depth":        "1",
		"Content-Type": "application/xml; charset=utf-8",
	}, []byte(propfindBody))
	if err != nil {
		return nil, err
	}
	if resp.Status == http.StatusNotFound || resp.Status == http.StatusConflict {
		// A new sync root may be absent (Jianguoyun returns 409 for missing parent);
		// the configured DAV endpoint must exist.
		return nil, c.Test()
	}
	if resp.Status == http.StatusUnauthorized || resp.Status == http.StatusForbidden {
		return nil, davStatusError("WebDAV 认证或权限失败", resp)
	}
	if resp.Status != http.StatusMultiStatus && resp.Status != http.StatusOK {
		return nil, davStatusError("WebDAV PROPFIND 失败", resp)
	}
	var ms davMultistatus
	if err := xml.Unmarshal(resp.Body, &ms); err != nil {
		return nil, fmt.Errorf("解析 WebDAV 目录失败: %w", err)
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range ms.Responses {
		rel, ok := stripDAVHref(r.Href, spaceDecodedPrefix, spaceDecodedPrefix)
		if !ok || rel == "" || strings.Contains(rel, "/") || strings.HasPrefix(rel, ".") || rel == "node_modules" {
			continue
		}
		prop, ok := pickDAVProp(r.Propstats)
		if !ok || prop.ResourceType.Collection == nil {
			continue
		}
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out, nil
}

const (
	maxDAVDepth = 128
	maxDAVDirs  = 10000
)

func (c *webdavClient) List(prefix string) ([]RemoteObject, error) {
	spaceBaseRel := joinSlash(c.root, prefix)
	spaceDecodedPrefix := strings.TrimRight(c.baseURL.Path, "/")
	if spaceBaseRel != "" {
		spaceDecodedPrefix += "/" + spaceBaseRel
	}
	spaceDecodedPrefix = strings.TrimRight(spaceDecodedPrefix, "/")

	queue := []string{""}
	seenDirs := map[string]bool{"": true}
	var out []RemoteObject

	for len(queue) > 0 {
		dirRel := queue[0]
		queue = queue[1:]

		reqURL := c.urlFor(c.root, prefix, dirRel)
		if !strings.HasSuffix(reqURL, "/") {
			reqURL += "/"
		}
		resp, err := c.do("PROPFIND", reqURL, map[string]string{
			"Depth":        "1",
			"Content-Type": "application/xml; charset=utf-8",
		}, []byte(propfindBody))
		if err != nil {
			return nil, err
		}
		if resp.Status == http.StatusNotFound || resp.Status == http.StatusConflict {
			if dirRel == "" {
				return nil, c.Test() // Space directory may not have been created yet.
			}
			continue
		}
		if resp.Status == http.StatusUnauthorized || resp.Status == http.StatusForbidden {
			return nil, davStatusError("WebDAV 认证或权限失败", resp)
		}
		if resp.Status != http.StatusMultiStatus && resp.Status != http.StatusOK {
			return nil, davStatusError("WebDAV PROPFIND 失败", resp)
		}

		var ms davMultistatus
		if err := xml.Unmarshal(resp.Body, &ms); err != nil {
			return nil, fmt.Errorf("解析 WebDAV 目录失败: %w", err)
		}

		curDirAbs := spaceDecodedPrefix
		if dirRel != "" {
			curDirAbs += "/" + dirRel
		}

		for _, r := range ms.Responses {
			rel, ok := stripDAVHref(r.Href, spaceDecodedPrefix, curDirAbs)
			if !ok || rel == "" {
				continue
			}
			prop, ok := pickDAVProp(r.Propstats)
			if !ok {
				continue
			}
			if prop.ResourceType.Collection != nil {
				if shouldDescendRemoteDir(rel) && !seenDirs[rel] {
					if strings.Count(rel, "/")+1 > maxDAVDepth || len(seenDirs) >= maxDAVDirs {
						return nil, errors.New("WebDAV 目录层数或目录数量超过上限，无法获取完整列表")
					}
					seenDirs[rel] = true
					queue = append(queue, rel)
				}
				continue
			}
			var size int64
			if prop.ContentLength != "" {
				size, _ = strconv.ParseInt(strings.TrimSpace(prop.ContentLength), 10, 64)
			}
			var modUnix int64
			if prop.LastModified != "" {
				if t, err := http.ParseTime(strings.TrimSpace(prop.LastModified)); err == nil {
					modUnix = t.Unix()
				} else if t, err := time.Parse(time.RFC3339, strings.TrimSpace(prop.LastModified)); err == nil {
					modUnix = t.Unix()
				}
			}
			out = append(out, RemoteObject{
				Path:        rel,
				Size:        size,
				ETag:        cleanETag(prop.ETag),
				ModTimeUnix: modUnix,
			})
		}
	}
	return out, nil
}

func shouldDescendRemoteDir(rel string) bool {
	if rel == ".arcmd" || rel == ".arcmd/templates" {
		return true
	}
	if strings.HasPrefix(rel, ".arcmd/templates/") {
		rest := strings.TrimPrefix(rel, ".arcmd/templates/")
		for _, seg := range strings.Split(rest, "/") {
			if strings.HasPrefix(seg, ".") || seg == "node_modules" {
				return false
			}
		}
		return true
	}
	for _, seg := range strings.Split(rel, "/") {
		if strings.HasPrefix(seg, ".") || seg == "node_modules" {
			return false
		}
	}
	return true
}

func stripDAVHref(href, spacePrefix, curDirAbs string) (string, bool) {
	href = strings.TrimSpace(href)
	if href == "" {
		return "", false
	}
	u, err := url.Parse(href)
	if err != nil {
		return "", false
	}
	rawPath := u.EscapedPath()
	if rawPath == "" {
		rawPath = u.Path
	}
	decoded, err := url.PathUnescape(rawPath)
	if err != nil {
		decoded = u.Path
	}
	decoded = strings.TrimRight(path.Clean("/"+strings.TrimLeft(decoded, "/")), "/")
	if decoded == curDirAbs || decoded == spacePrefix {
		return "", false
	}
	if spacePrefix != "" && spacePrefix != "/" {
		if !strings.HasPrefix(decoded, spacePrefix+"/") {
			return "", false
		}
		return strings.TrimPrefix(decoded, spacePrefix+"/"), true
	}
	return strings.TrimPrefix(decoded, "/"), true
}

func pickDAVProp(stats []davPropstat) (davProp, bool) {
	if len(stats) == 0 {
		return davProp{}, false
	}
	for _, s := range stats {
		if s.Status == "" || strings.Contains(s.Status, " 200 ") || strings.HasSuffix(strings.TrimSpace(s.Status), " 200") {
			return s.Prop, true
		}
	}
	return davProp{}, false
}

func (c *webdavClient) ensureDir(prefix, relDir string) error {
	full := joinSlash(c.root, prefix, relDir)
	if full == "" {
		return nil
	}
	parts := strings.Split(full, "/")
	cur := ""
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		cur = joinSlash(cur, seg)
		if c.knownDirs[cur] {
			continue
		}
		dirURL := c.urlFor(cur)
		if !strings.HasSuffix(dirURL, "/") {
			dirURL += "/"
		}
		resp, err := c.do("PROPFIND", dirURL, map[string]string{
			"Depth":        "0",
			"Content-Type": "application/xml; charset=utf-8",
		}, []byte(propfindBody))
		if err != nil {
			return err
		}
		if resp.Status == http.StatusMultiStatus || resp.Status == http.StatusOK {
			c.knownDirs[cur] = true
			continue
		}
		if resp.Status != http.StatusNotFound && resp.Status != http.StatusConflict {
			return davStatusError(fmt.Sprintf("检查 WebDAV 目录 %s 失败", cur), resp)
		}
		mkResp, err := c.do("MKCOL", dirURL, nil, nil)
		if err != nil {
			return err
		}
		if (mkResp.Status < 200 || mkResp.Status >= 300) && mkResp.Status != http.StatusMethodNotAllowed {
			return davStatusError(fmt.Sprintf("创建 WebDAV 目录 %s 失败", cur), mkResp)
		}
		c.knownDirs[cur] = true
	}
	return nil
}

func (c *webdavClient) Get(prefix, rel string) ([]byte, RemoteObject, error) {
	resp, err := c.doGet(c.urlFor(c.root, prefix, rel), nil)
	if err != nil {
		return nil, RemoteObject{}, err
	}
	return parseDAVGetResponse(rel, resp)
}

// davError is an answer of the server other than the expected one.
type davError struct {
	status int
	text   string
}

func (e *davError) Error() string { return e.text }

func davStatusError(prefix string, resp httpResponse) error {
	text := fmt.Sprintf("%s (HTTP %d)", prefix, resp.Status)
	if summary := summarizeErrorBody(resp.Body); summary != "" {
		text += ": " + summary
	}
	return &davError{resp.Status, text}
}

func parseDAVGetResponse(rel string, resp httpResponse) ([]byte, RemoteObject, error) {
	if resp.Status == http.StatusNotFound || ((rel == remoteSpacesIndexPath || rel == e2eKeyFilePath) && resp.Status == http.StatusConflict) {
		return nil, RemoteObject{}, fmt.Errorf("%w: WebDAV 下载 %s 失败 (HTTP %d)", errRemoteNotFound, rel, resp.Status)
	}
	if resp.Status != http.StatusOK {
		return nil, RemoteObject{}, davStatusError(fmt.Sprintf("WebDAV 下载 %s 失败", rel), resp)
	}
	if enc := strings.TrimSpace(headerIgnoreCase(resp.Headers, "Content-Encoding")); enc != "" && !strings.EqualFold(enc, "identity") {
		return nil, RemoteObject{}, fmt.Errorf("WebDAV 下载 %s 返回了未请求的内容编码 %q", rel, enc)
	}
	var modUnix int64
	if lm := headerIgnoreCase(resp.Headers, "Last-Modified"); lm != "" {
		if t, err := http.ParseTime(lm); err == nil {
			modUnix = t.Unix()
		}
	}
	rawETag := strings.TrimSpace(headerIgnoreCase(resp.Headers, "ETag"))
	return resp.Body, RemoteObject{
		Path:        rel,
		Size:        int64(len(resp.Body)),
		ETag:        cleanETag(rawETag),
		RawETag:     rawETag,
		ModTimeUnix: modUnix,
	}, nil
}

func (c *webdavClient) GetBatch(prefix string, rels []string) ([]RemoteGetResult, error) {
	if len(rels) == 0 {
		return nil, nil
	}
	out := make([]RemoteGetResult, len(rels))
	for start := 0; start < len(rels); start += davBatchChunkSize {
		end := start + davBatchChunkSize
		if end > len(rels) {
			end = len(rels)
		}
		chunk := rels[start:end]
		reqs := make([]httpBatchRequest, len(chunk))
		for i, rel := range chunk {
			reqs[i] = c.request(http.MethodGet, c.urlFor(c.root, prefix, rel), nil, nil)
		}
		resps, err := sdkDoHTTPBatch(reqs)
		if err != nil {
			return nil, err
		}
		for i, r := range resps {
			idx := start + i
			if r.Err != nil {
				out[idx] = RemoteGetResult{Err: r.Err}
				continue
			}
			resp := r.Resp
			if isRetryableDAVStatus(resp.Status) {
				if c.sleep != nil {
					c.sleep(c.retryDelay(resp, 0))
				}
				retryResp, rerr := c.do(http.MethodGet, reqs[i].URL, nil, nil)
				if rerr != nil {
					out[idx] = RemoteGetResult{Err: rerr}
					continue
				}
				resp = retryResp
			}
			resp, err := c.followGetRedirects(reqs[i], resp)
			if err != nil {
				out[idx] = RemoteGetResult{Err: err}
				continue
			}
			data, meta, perr := parseDAVGetResponse(chunk[i], resp)
			out[idx] = RemoteGetResult{Data: data, Meta: meta, Err: perr}
		}
	}
	return out, nil
}

func (c *webdavClient) PutSpacesIndex(data []byte, previous *indexRevision) error {
	if err := c.ensureDir("", path.Dir(remoteSpacesIndexPath)); err != nil {
		return err
	}
	target := c.urlFor(c.root, remoteSpacesIndexPath)
	headers, err := indexPutHeaders(previous)
	if err == nil {
		resp, err := c.do(http.MethodPut, target, headers, data)
		if err != nil {
			return err
		}
		if resp.Status >= 200 && resp.Status < 300 {
			return nil
		}
		if resp.Status == http.StatusPreconditionFailed || resp.Status == http.StatusConflict || resp.Status == http.StatusNotImplemented {
			return c.handleConditionalIndexRejection(target, data, previous, headers, resp)
		}
		return indexPutResult(resp, nil)
	}
	// A DAV server may expose its strong validator only through PROPFIND.
	// Bind that validator to the exact bytes we merged before using it in a PUT.
	if meta, ok := c.statFile(target); ok {
		if headers, err = indexPutHeaders(&indexRevision{etag: meta.ETag, rawETag: meta.RawETag}); err == nil {
			readHeaders := map[string]string{"If-Match": headers["If-Match"]}
			preconditionFailed, err := c.verifyIndexContents(target, readHeaders, previous.contentHash)
			if err == nil {
				return indexPutResult(c.do(http.MethodPut, target, headers, data))
			}
			if !preconditionFailed {
				return err
			}
			// Some servers never accept the strong DAV property for the HTTP
			// representation. Recheck the original bytes under an exclusive lock.
		}
	}
	return c.putLockedIndex(target, data, previous.contentHash)
}

// handleConditionalIndexRejection distinguishes a real concurrent write from a
// WebDAV server (such as Jianguoyun) that rejects If-Match / If-None-Match or
// expects a different ETag quoting style.
func (c *webdavClient) handleConditionalIndexRejection(target string, data []byte, previous *indexRevision, sentHeaders map[string]string, origResp httpResponse) error {
	origErr := indexPutResult(origResp, nil)
	if previous == nil {
		// Re-check whether another device actually created the index.
		getResp, getErr := c.doGet(target, nil)
		if getErr != nil {
			return origErr
		}
		if getResp.Status == http.StatusNotFound || getResp.Status == http.StatusConflict {
			// Server rejected If-None-Match: * even though the file is absent.
			return indexPutResult(c.do(http.MethodPut, target, map[string]string{
				"Content-Type": mimeForPath(remoteSpacesIndexPath),
			}, data))
		}
		return origErr
	}
	if previous.contentHash == "" {
		return origErr
	}

	unchanged, err := c.checkIndexUnchanged(target, previous)
	if err != nil {
		return err
	}
	if !unchanged {
		return origErr
	}

	// The remote file has not changed; try alternate ETag quoting (quoted vs unquoted).
	if alt := previous.alternateIfMatchValue(sentHeaders["If-Match"]); alt != "" {
		altResp, altErr := c.do(http.MethodPut, target, map[string]string{
			"Content-Type": mimeForPath(remoteSpacesIndexPath),
			"If-Match":     alt,
		}, data)
		if altErr != nil {
			return altErr
		}
		if altResp.Status >= 200 && altResp.Status < 300 {
			return nil
		}
		if altResp.Status != http.StatusPreconditionFailed && altResp.Status != http.StatusConflict {
			return indexPutResult(altResp, nil)
		}
	}

	// Server rejected If-Match on PUT even though the file is unchanged.
	// Try an exclusive DAV write lock first.
	lockErr := c.putLockedIndex(target, data, previous.contentHash)
	if lockErr == nil {
		return nil
	}
	if errors.Is(lockErr, errIndexChanged) {
		// Re-verify whether the file actually changed vs LOCK rejecting If-Match: *.
		stillUnchanged, verr := c.checkIndexUnchanged(target, previous)
		if verr != nil {
			return verr
		}
		if !stillUnchanged {
			return lockErr
		}
	}

	// Neither If-Match nor DAV LOCK is accepted by this server. Verify one last
	// time that the remote bytes match what we merged, then write unconditionally.
	if _, verr := c.verifyIndexContents(target, nil, previous.contentHash); verr != nil {
		return verr
	}
	return indexPutResult(c.do(http.MethodPut, target, map[string]string{
		"Content-Type": mimeForPath(remoteSpacesIndexPath),
	}, data))
}

func (c *webdavClient) checkIndexUnchanged(target string, previous *indexRevision) (bool, error) {
	resp, err := c.doGet(target, nil)
	if err != nil {
		return false, err
	}
	if resp.Status == http.StatusNotFound || resp.Status == http.StatusConflict {
		return false, nil
	}
	curData, curMeta, err := parseDAVGetResponse(remoteSpacesIndexPath, resp)
	if err != nil {
		return false, err
	}
	if sha256HexBytes(curData) != previous.contentHash {
		return false, nil
	}
	if curMeta.ETag != "" && previous.etag != "" && etagValue(curMeta.ETag) != etagValue(previous.etag) {
		return false, nil
	}
	return true, nil
}

func (c *webdavClient) verifyIndexContents(target string, headers map[string]string, expectedHash string) (bool, error) {
	resp, err := c.doGet(target, headers)
	if err != nil {
		return false, err
	}
	if resp.Status == http.StatusPreconditionFailed {
		return true, errIndexChanged
	}
	if resp.Status == http.StatusNotFound {
		return false, errIndexChanged
	}
	data, _, err := parseDAVGetResponse(remoteSpacesIndexPath, resp)
	if err != nil {
		return false, err
	}
	if sha256HexBytes(data) != expectedHash {
		return false, errIndexChanged
	}
	return false, nil
}

// A weak ETag cannot guard an If-Match write. Take an exclusive DAV write lock,
// verify that the bytes we merged are still current, and submit the token on PUT.
func (c *webdavClient) putLockedIndex(target string, data []byte, expectedHash string) (err error) {
	const lockBody = `<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	resp, err := c.do("LOCK", target, map[string]string{
		"Content-Type": "application/xml; charset=utf-8", "Depth": "0", "Timeout": "Second-60", "If-Match": "*",
	}, []byte(lockBody))
	if err != nil {
		return err
	}
	if resp.Status == http.StatusNotFound || resp.Status == http.StatusPreconditionFailed || resp.Status == http.StatusLocked {
		return errIndexChanged
	}
	if resp.Status != http.StatusOK {
		return fmt.Errorf("WebDAV 未提供空间索引的强 ETag，且无法获得写锁 (HTTP %d)", resp.Status)
	}
	token := strings.TrimSpace(headerIgnoreCase(resp.Headers, "Lock-Token"))
	if len(token) < 3 || token[0] != '<' || token[len(token)-1] != '>' || strings.ContainsAny(token[1:len(token)-1], "<> \t\r\n") {
		return errors.New("WebDAV 未返回有效的 Lock-Token")
	}
	defer func() {
		unlock, unlockErr := c.do("UNLOCK", target, map[string]string{"Lock-Token": token}, nil)
		if unlockErr == nil && unlock.Status != http.StatusNoContent {
			unlockErr = fmt.Errorf("释放 WebDAV 写锁失败 (HTTP %d)", unlock.Status)
		}
		err = errors.Join(err, unlockErr)
	}()
	if _, err := c.verifyIndexContents(target, nil, expectedHash); err != nil {
		return err
	}
	return indexPutResult(c.do(http.MethodPut, target, map[string]string{
		"Content-Type": mimeForPath(remoteSpacesIndexPath), "If": "(" + token + ")",
	}, data))
}

func (c *webdavClient) Put(prefix, rel string, data []byte) (RemoteObject, error) {
	dir := path.Dir(rel)
	if dir == "." {
		dir = ""
	}
	if err := c.ensureDir(prefix, dir); err != nil {
		return RemoteObject{}, err
	}
	target := c.urlFor(c.root, prefix, rel)
	resp, err := c.do(http.MethodPut, target, map[string]string{
		"Content-Type": mimeForPath(rel),
	}, data)
	if err != nil {
		return RemoteObject{}, err
	}
	return c.parseDAVPutResponse(target, rel, int64(len(data)), resp)
}

func (c *webdavClient) parseDAVPutResponse(target, rel string, size int64, resp httpResponse) (RemoteObject, error) {
	if resp.Status < 200 || resp.Status >= 300 {
		return RemoteObject{}, davStatusError(fmt.Sprintf("WebDAV 上传 %s 失败", rel), resp)
	}
	etag := cleanETag(headerIgnoreCase(resp.Headers, "ETag"))
	var modUnix int64
	if lm := headerIgnoreCase(resp.Headers, "Last-Modified"); lm != "" {
		if t, err := http.ParseTime(lm); err == nil {
			modUnix = t.Unix()
		}
	}
	if etag == "" {
		// Some WebDAV servers omit ETag on PUT; probe Depth: 0 so baseline matches List().
		if meta, ok := c.statFile(target); ok {
			etag = meta.ETag
			if meta.ModTimeUnix != 0 {
				modUnix = meta.ModTimeUnix
			}
		}
	}
	if modUnix == 0 {
		modUnix = c.now().Unix()
	}
	return RemoteObject{
		Path:        rel,
		Size:        size,
		ETag:        etag,
		ModTimeUnix: modUnix,
	}, nil
}

func (c *webdavClient) PutBatch(prefix string, items []RemotePutItem) ([]RemotePutResult, error) {
	if len(items) == 0 {
		return nil, nil
	}
	reqs := make([]httpBatchRequest, 0, len(items))
	reqIdx := make([]int, 0, len(items))
	targets := make([]string, len(items))
	out := make([]RemotePutResult, len(items))
	for i, it := range items {
		dir := path.Dir(it.Rel)
		if dir == "." {
			dir = ""
		}
		if err := c.ensureDir(prefix, dir); err != nil {
			out[i] = RemotePutResult{Err: err}
			continue
		}
		target := c.urlFor(c.root, prefix, it.Rel)
		targets[i] = target
		reqIdx = append(reqIdx, i)
		reqs = append(reqs, c.request(http.MethodPut, target, map[string]string{"Content-Type": mimeForPath(it.Rel)}, it.Data))
	}
	if len(reqs) == 0 {
		return out, nil
	}
	for start := 0; start < len(reqs); start += davBatchChunkSize {
		end := start + davBatchChunkSize
		if end > len(reqs) {
			end = len(reqs)
		}
		resps, err := sdkDoHTTPBatch(reqs[start:end])
		if err != nil {
			return nil, err
		}
		for j, r := range resps {
			i := reqIdx[start+j]
			if r.Err != nil {
				out[i] = RemotePutResult{Err: r.Err}
				continue
			}
			resp := r.Resp
			if isRetryableDAVStatus(resp.Status) {
				if c.sleep != nil {
					c.sleep(c.retryDelay(resp, 0))
				}
				retryResp, rerr := c.do(http.MethodPut, targets[i], map[string]string{"Content-Type": mimeForPath(items[i].Rel)}, items[i].Data)
				if rerr != nil {
					out[i] = RemotePutResult{Err: rerr}
					continue
				}
				resp = retryResp
			}
			meta, perr := c.parseDAVPutResponse(targets[i], items[i].Rel, int64(len(items[i].Data)), resp)
			out[i] = RemotePutResult{Meta: meta, Err: perr}
		}
	}
	return out, nil
}

func (c *webdavClient) statFile(target string) (RemoteObject, bool) {
	resp, err := c.do("PROPFIND", target, map[string]string{
		"Depth":        "0",
		"Content-Type": "application/xml; charset=utf-8",
	}, []byte(propfindBody))
	if err != nil || (resp.Status != http.StatusMultiStatus && resp.Status != http.StatusOK) {
		return RemoteObject{}, false
	}
	var ms davMultistatus
	if xml.Unmarshal(resp.Body, &ms) != nil || len(ms.Responses) == 0 {
		return RemoteObject{}, false
	}
	prop, ok := pickDAVProp(ms.Responses[0].Propstats)
	if !ok {
		return RemoteObject{}, false
	}
	var modUnix int64
	if prop.LastModified != "" {
		if t, err := http.ParseTime(strings.TrimSpace(prop.LastModified)); err == nil {
			modUnix = t.Unix()
		}
	}
	rawETag := strings.TrimSpace(prop.ETag)
	return RemoteObject{
		ETag:        cleanETag(rawETag),
		RawETag:     rawETag,
		ModTimeUnix: modUnix,
	}, true
}

func (c *webdavClient) Delete(prefix, rel string) error {
	resp, err := c.do(http.MethodDelete, c.urlFor(c.root, prefix, rel), nil, nil)
	if err != nil {
		return err
	}
	if resp.Status == http.StatusNotFound {
		return nil
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return davStatusError(fmt.Sprintf("WebDAV 删除 %s 失败", rel), resp)
	}
	return nil
}
