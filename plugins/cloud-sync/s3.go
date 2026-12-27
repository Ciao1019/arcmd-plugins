package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type s3Client struct {
	endpoint      *url.URL
	region        string
	bucket        string
	accessKey     string
	secretKey     string
	prefix        string
	pathStyle     bool
	allowInsecure bool
	now           func() time.Time
	sleep         func(time.Duration)
}

func newS3Client(endpoint, region, bucket, accessKey, secretKey, prefix string, pathStyle, allowInsecure bool) (*s3Client, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil, errors.New("请填写 S3 Endpoint")
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return nil, fmt.Errorf("无效的 S3 Endpoint: %q", endpoint)
	}
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		return nil, errors.New("请填写 S3 Bucket")
	}
	accessKey = strings.TrimSpace(accessKey)
	secretKey = strings.TrimSpace(secretKey)
	if accessKey == "" || secretKey == "" {
		return nil, errors.New("请填写 S3 Access Key ID 与 Secret Access Key")
	}
	region = strings.TrimSpace(region)
	if region == "" {
		region = "auto"
	}
	host := u.Hostname()
	if net.ParseIP(host) != nil || strings.EqualFold(host, "localhost") || strings.Trim(u.Path, "/") != "" {
		pathStyle = true
	}
	return &s3Client{
		endpoint:      u,
		region:        region,
		bucket:        bucket,
		accessKey:     accessKey,
		secretKey:     secretKey,
		prefix:        strings.Trim(prefix, "/"),
		pathStyle:     pathStyle,
		allowInsecure: allowInsecure,
		now:           time.Now,
		sleep:         time.Sleep,
	}, nil
}

func isBackblazeB2Host(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return host == "backblazeb2.com" || strings.HasSuffix(host, ".backblazeb2.com")
}

func (c *s3Client) Name() string { return "S3" }

func normalizeS3Host(u *url.URL) string {
	if u == nil {
		return ""
	}
	hostname := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" || (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		if strings.Contains(hostname, ":") {
			return "[" + hostname + "]"
		}
		return hostname
	}
	return net.JoinHostPort(hostname, port)
}

func (c *s3Client) TargetID(prefix string) string {
	return fmt.Sprintf("s3|%s://%s%s|%s|%s",
		strings.ToLower(c.endpoint.Scheme),
		normalizeS3Host(c.endpoint),
		strings.TrimRight(c.endpoint.Path, "/"),
		c.bucket,
		joinSlash(c.prefix, prefix),
	)
}

func (c *s3Client) Test() error {
	testPrefix := c.prefix
	if testPrefix != "" {
		testPrefix += "/"
	}
	_, err := c.listOnce(testPrefix, "", "", 1)
	return err
}

func (c *s3Client) ListSpaces() ([]string, error) {
	rootPrefix := c.prefix
	if rootPrefix != "" {
		rootPrefix += "/"
	}
	seen := map[string]bool{}
	var out []string
	err := c.listPages(rootPrefix, "/", func(res s3ListBucketResult) error {
		for _, cp := range res.CommonPrefixes {
			p := strings.TrimPrefix(cp.Prefix, "/")
			p, ok := strings.CutPrefix(p, rootPrefix)
			if !ok {
				return errors.New("S3 返回了请求前缀以外的空间")
			}
			name := strings.Trim(p, "/")
			if name == "" || strings.Contains(name, "/") || strings.HasPrefix(name, ".") || name == "node_modules" {
				continue
			}
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

func (c *s3Client) List(prefix string) ([]RemoteObject, error) {
	fullPrefix := joinSlash(c.prefix, prefix)
	if fullPrefix != "" {
		fullPrefix += "/"
	}
	var out []RemoteObject
	err := c.listPages(fullPrefix, "", func(res s3ListBucketResult) error {
		for _, obj := range res.Contents {
			key := strings.TrimPrefix(obj.Key, "/")
			rel, ok := strings.CutPrefix(key, fullPrefix)
			if !ok {
				return errors.New("S3 返回了请求前缀以外的对象")
			}
			if rel == "" || strings.HasSuffix(rel, "/") {
				continue
			}
			if key != obj.Key {
				// Some gateways spell in-prefix keys as absolute paths. Confirm
				// that the actual in-prefix object exists before accepting the alias.
				if err := c.checkListedAlias(key, obj.ETag, obj.Size); err != nil {
					return err
				}
			}
			var modUnix int64
			if t, err := time.Parse(time.RFC3339Nano, obj.LastModified); err == nil {
				modUnix = t.Unix()
			} else if t, err := time.Parse(time.RFC3339, obj.LastModified); err == nil {
				modUnix = t.Unix()
			}
			out = append(out, RemoteObject{
				Path:        rel,
				Size:        obj.Size,
				ETag:        cleanETag(obj.ETag),
				ModTimeUnix: modUnix,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (c *s3Client) checkListedAlias(key, etag string, size int64) error {
	resp, err := c.do(http.MethodHead, key, nil, nil, nil)
	if err != nil {
		return err
	}
	if resp.Status != http.StatusOK {
		return fmt.Errorf("无法核对 S3 列表中的非标准对象路径 (HTTP %d)", resp.Status)
	}
	actualSize, err := strconv.ParseInt(headerIgnoreCase(resp.Headers, "Content-Length"), 10, 64)
	if err != nil || actualSize != size || cleanETag(etag) == "" || cleanETag(headerIgnoreCase(resp.Headers, "ETag")) != cleanETag(etag) {
		return errors.New("S3 列表中的非标准对象路径与请求前缀内的对象不一致")
	}
	return nil
}

// Deletions depend on an exhaustive listing. Never expose a partial result.
const maxS3ListPages = 10000

func (c *s3Client) listPages(prefix, delimiter string, visit func(s3ListBucketResult) error) error {
	seen := map[string]bool{}
	token := ""
	for range maxS3ListPages {
		page, err := c.listOnce(prefix, delimiter, token, 1000)
		if err != nil {
			return err
		}
		if !page.IsTruncated && page.NextContinuationToken != "" {
			return errors.New("S3 列表不完整：末页仍包含分页标记")
		}
		if delimiter == "" && len(page.CommonPrefixes) != 0 {
			return errors.New("S3 列表不完整：文件枚举返回了未展开的目录")
		}
		if err := visit(page); err != nil {
			return err
		}
		if !page.IsTruncated {
			return nil
		}
		token = page.NextContinuationToken
		if strings.TrimSpace(token) == "" || seen[token] {
			return errors.New("S3 列表不完整：缺失或重复的分页标记")
		}
		seen[token] = true
	}
	return fmt.Errorf("S3 列表超过 %d 页", maxS3ListPages)
}

type s3ListBucketResult struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

func (c *s3Client) listOnce(fullPrefix, delimiter, continuationToken string, maxKeys int) (s3ListBucketResult, error) {
	q := map[string]string{
		"list-type": "2",
		"max-keys":  fmt.Sprintf("%d", maxKeys),
	}
	if fullPrefix != "" {
		q["prefix"] = fullPrefix
	}
	if delimiter != "" {
		q["delimiter"] = delimiter
	}
	if continuationToken != "" {
		q["continuation-token"] = continuationToken
	}
	resp, err := c.do(http.MethodGet, "", q, nil, nil)
	// Retry only this read-only page, keeping its prefix and continuation token.
	for _, delay := range [...]time.Duration{2 * time.Second, 4 * time.Second} {
		if !isRetryableLookupError(err) {
			break
		}
		c.sleep(delay)
		resp, err = c.do(http.MethodGet, "", q, nil, nil)
	}
	if err != nil {
		return s3ListBucketResult{}, err
	}
	if resp.Status >= 300 {
		return s3ListBucketResult{}, parseS3Error(resp.Status, resp.Body, resp.Headers)
	}
	var parsed s3ListBucketResult
	if err := xml.Unmarshal(resp.Body, &parsed); err != nil {
		return s3ListBucketResult{}, fmt.Errorf("解析 S3 列表响应失败: %w", err)
	}
	return parsed, nil
}

func isRetryableLookupError(err error) bool {
	// The WASM bridge preserves the host error code but serializes net.DNSError as text.
	var he *hostError
	if !errors.As(err, &he) || he.Code != "network_error" {
		return false
	}
	s := he.Message
	return (strings.HasPrefix(s, "lookup ") || strings.Contains(s, ": lookup ")) &&
		(strings.HasSuffix(s, ": no such host") || strings.HasSuffix(s, ": server misbehaving") || strings.HasSuffix(s, ": i/o timeout"))
}

func (c *s3Client) Get(prefix, rel string) ([]byte, RemoteObject, error) {
	key := joinSlash(c.prefix, prefix, rel)
	resp, err := c.do(http.MethodGet, key, nil, nil, nil)
	if err != nil {
		return nil, RemoteObject{}, err
	}
	return parseS3GetResponse(rel, resp)
}

func parseS3GetResponse(rel string, resp httpResponse) ([]byte, RemoteObject, error) {
	if resp.Status == http.StatusNotFound {
		return nil, RemoteObject{}, fmt.Errorf("%w: %v", errRemoteNotFound, parseS3Error(resp.Status, resp.Body, resp.Headers))
	}
	if resp.Status != http.StatusOK {
		return nil, RemoteObject{}, parseS3Error(resp.Status, resp.Body, resp.Headers)
	}
	if enc := strings.TrimSpace(headerIgnoreCase(resp.Headers, "Content-Encoding")); enc != "" && !strings.EqualFold(enc, "identity") {
		return nil, RemoteObject{}, fmt.Errorf("S3 下载 %s 返回了未请求的内容编码 %q", rel, enc)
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

func (c *s3Client) GetBatch(prefix string, rels []string) ([]RemoteGetResult, error) {
	if len(rels) == 0 {
		return nil, nil
	}
	reqs := make([]httpBatchRequest, len(rels))
	for i, rel := range rels {
		key := joinSlash(c.prefix, prefix, rel)
		reqs[i] = c.prepareRequest(http.MethodGet, key, nil, nil, nil)
	}
	resps, err := sdkDoHTTPBatch(reqs)
	if err != nil {
		return nil, err
	}
	out := make([]RemoteGetResult, len(rels))
	for i, r := range resps {
		if r.Err != nil {
			out[i] = RemoteGetResult{Err: r.Err}
			continue
		}
		data, meta, perr := parseS3GetResponse(rels[i], r.Resp)
		out[i] = RemoteGetResult{Data: data, Meta: meta, Err: perr}
	}
	return out, nil
}

func (c *s3Client) PutSpacesIndex(data []byte, previous *indexRevision) error {
	key := joinSlash(c.prefix, remoteSpacesIndexPath)
	headers, err := indexPutHeaders(previous)
	if err == nil {
		return c.putConditionalIndex(key, data, previous, headers)
	}
	// Some S3 gateways or edge proxies weaken or omit ETag on GET (e.g. compression).
	// Probe HEAD for a strong ETag and bind it to the merged bytes before PUT.
	headResp, headErr := c.do(http.MethodHead, key, nil, nil, nil)
	if headErr != nil {
		return headErr
	}
	if headResp.Status == http.StatusNotFound {
		return errIndexChanged
	}
	if headResp.Status != http.StatusOK {
		return parseS3Error(headResp.Status, headResp.Body, headResp.Headers)
	}
	headRawETag := strings.TrimSpace(headerIgnoreCase(headResp.Headers, "ETag"))
	headETag := cleanETag(headRawETag)
	headers, err = indexPutHeaders(&indexRevision{etag: headETag, rawETag: headRawETag})
	if err != nil {
		return err
	}
	if err := c.verifyIndexContents(key, headers["If-Match"], previous.contentHash); err != nil {
		return err
	}
	return c.putConditionalIndex(key, data, previous, headers)
}

func isS3ConditionalUnsupported(host string, resp httpResponse) bool {
	if resp.Status == http.StatusNotImplemented && isBackblazeB2Host(host) {
		return true
	}
	if resp.Status != http.StatusBadRequest && resp.Status != http.StatusNotImplemented {
		return false
	}
	var e s3ErrorXML
	if len(resp.Body) > 0 && xml.Unmarshal(resp.Body, &e) == nil {
		if strings.EqualFold(e.Code, "NotImplemented") || strings.EqualFold(e.Code, "UnsupportedHeader") {
			return true
		}
		if strings.EqualFold(e.Code, "InvalidArgument") {
			low := strings.ToLower(e.Message)
			if strings.Contains(low, "if-match") || strings.Contains(low, "if-none-match") || strings.Contains(low, "not implemented") {
				return true
			}
		}
	}
	return false
}

func (c *s3Client) putConditionalIndex(key string, data []byte, previous *indexRevision, headers map[string]string) error {
	resp, err := c.do(http.MethodPut, key, nil, headers, data)
	if err != nil || !isS3ConditionalUnsupported(c.endpoint.Hostname(), resp) {
		return indexPutResult(resp, err)
	}

	// Providers such as Aliyun OSS, Tencent COS, older MinIO, and Backblaze B2
	// can reject conditional PutObject headers (If-Match / If-None-Match) with
	// HTTP 400/501 NotImplemented. Recheck the merged revision immediately
	// before a best-effort unconditional write.
	current, _, err := c.Get("", remoteSpacesIndexPath)
	switch {
	case errors.Is(err, errRemoteNotFound):
		if previous != nil {
			return errIndexChanged
		}
	case err != nil:
		return err
	case previous == nil || previous.contentHash == "" || sha256HexBytes(current) != previous.contentHash:
		return errIndexChanged
	}
	return indexPutResult(c.do(http.MethodPut, key, nil, map[string]string{
		"Content-Type": mimeForPath(remoteSpacesIndexPath),
	}, data))
}

func (c *s3Client) verifyIndexContents(key, ifMatch, expectedHash string) error {
	var extra map[string]string
	if ifMatch != "" {
		extra = map[string]string{"If-Match": ifMatch}
	}
	resp, err := c.do(http.MethodGet, key, nil, extra, nil)
	if err != nil {
		return err
	}
	if ifMatch != "" && isS3ConditionalUnsupported(c.endpoint.Hostname(), resp) {
		resp, err = c.do(http.MethodGet, key, nil, nil, nil)
		if err != nil {
			return err
		}
	}
	if resp.Status == http.StatusPreconditionFailed || resp.Status == http.StatusNotFound {
		return errIndexChanged
	}
	data, _, err := parseS3GetResponse(remoteSpacesIndexPath, resp)
	if err != nil {
		return err
	}
	if sha256HexBytes(data) != expectedHash {
		return errIndexChanged
	}
	return nil
}

func (c *s3Client) Put(prefix, rel string, data []byte) (RemoteObject, error) {
	key := joinSlash(c.prefix, prefix, rel)
	headers := map[string]string{
		"Content-Type": mimeForPath(rel),
	}
	resp, err := c.do(http.MethodPut, key, nil, headers, data)
	if err != nil {
		return RemoteObject{}, err
	}
	return c.parseS3PutResponse(key, rel, int64(len(data)), resp)
}

func (c *s3Client) parseS3PutResponse(key, rel string, size int64, resp httpResponse) (RemoteObject, error) {
	if resp.Status >= 300 {
		return RemoteObject{}, parseS3Error(resp.Status, resp.Body, resp.Headers)
	}
	etag := cleanETag(headerIgnoreCase(resp.Headers, "ETag"))
	var modUnix int64
	if lm := headerIgnoreCase(resp.Headers, "Last-Modified"); lm != "" {
		if t, err := http.ParseTime(lm); err == nil {
			modUnix = t.Unix()
		}
	}
	if etag == "" {
		if headResp, herr := c.do(http.MethodHead, key, nil, nil, nil); herr == nil && headResp.Status < 300 {
			etag = cleanETag(headerIgnoreCase(headResp.Headers, "ETag"))
			if modUnix == 0 {
				if lm := headerIgnoreCase(headResp.Headers, "Last-Modified"); lm != "" {
					if t, err := http.ParseTime(lm); err == nil {
						modUnix = t.Unix()
					}
				}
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

func (c *s3Client) PutBatch(prefix string, items []RemotePutItem) ([]RemotePutResult, error) {
	if len(items) == 0 {
		return nil, nil
	}
	reqs := make([]httpBatchRequest, len(items))
	keys := make([]string, len(items))
	for i, it := range items {
		key := joinSlash(c.prefix, prefix, it.Rel)
		keys[i] = key
		reqs[i] = c.prepareRequest(http.MethodPut, key, nil, map[string]string{
			"Content-Type": mimeForPath(it.Rel),
		}, it.Data)
	}
	resps, err := sdkDoHTTPBatch(reqs)
	if err != nil {
		return nil, err
	}
	out := make([]RemotePutResult, len(items))
	for i, r := range resps {
		if r.Err != nil {
			out[i] = RemotePutResult{Err: r.Err}
			continue
		}
		meta, perr := c.parseS3PutResponse(keys[i], items[i].Rel, int64(len(items[i].Data)), r.Resp)
		out[i] = RemotePutResult{Meta: meta, Err: perr}
	}
	return out, nil
}

func (c *s3Client) Delete(prefix, rel string) error {
	key := joinSlash(c.prefix, prefix, rel)
	resp, err := c.do(http.MethodDelete, key, nil, nil, nil)
	if err != nil {
		return err
	}
	if resp.Status == http.StatusNotFound {
		return nil
	}
	if resp.Status >= 300 {
		return parseS3Error(resp.Status, resp.Body, resp.Headers)
	}
	return nil
}

func (c *s3Client) prepareRequest(method, objectKey string, query map[string]string, extraHeaders map[string]string, body []byte) httpBatchRequest {
	basePath := strings.TrimRight(c.endpoint.Path, "/")
	if basePath != "" {
		basePath = awsURIEncode(basePath, false)
	}
	host := normalizeS3Host(c.endpoint)
	var rawPath string
	if c.pathStyle {
		rawPath = basePath + "/" + awsURIEncode(c.bucket, true)
	} else {
		host = c.bucket + "." + host
		rawPath = basePath
	}
	if objectKey != "" {
		rawPath += "/" + awsURIEncode(objectKey, false)
	}
	if rawPath == "" {
		rawPath = "/"
	}

	canonicalQuery := buildCanonicalQuery(query)
	wireURL := strings.ToLower(c.endpoint.Scheme) + "://" + host + rawPath
	if canonicalQuery != "" {
		wireURL += "?" + canonicalQuery
	}

	now := c.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := sha256HexBytes(body)

	headers := map[string]string{
		"Host":                 host,
		"x-amz-date":           amzDate,
		"x-amz-content-sha256": payloadHash,
	}
	if method == http.MethodGet && objectKey != "" {
		headers["Accept-Encoding"] = "identity"
	}
	for k, v := range extraHeaders {
		headers[k] = v
	}

	canonicalHeaders, signedHeaders := buildCanonicalHeaders(headers)
	canonicalRequest := strings.Join([]string{
		method,
		rawPath,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := dateStamp + "/" + c.region + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256HexBytes([]byte(canonicalRequest)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+c.secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, c.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	headers["Authorization"] = fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.accessKey, scope, signedHeaders, signature,
	)

	return httpBatchRequest{
		Method:            method,
		URL:               wireURL,
		Headers:           headers,
		Body:              body,
		AllowInsecureHTTP: c.allowInsecure,
		NoRedirect:        true,
	}
}

func (c *s3Client) do(method, objectKey string, query map[string]string, extraHeaders map[string]string, body []byte) (httpResponse, error) {
	return sdkDoHTTP(c.prepareRequest(method, objectKey, query, extraHeaders, body))
}

func buildCanonicalQuery(q map[string]string) string {
	if len(q) == 0 {
		return ""
	}
	type kv struct{ k, v string }
	pairs := make([]kv, 0, len(q))
	for k, v := range q {
		pairs = append(pairs, kv{awsURIEncode(k, true), awsURIEncode(v, true)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

func buildCanonicalHeaders(headers map[string]string) (canonical string, signed string) {
	lower := make(map[string]string, len(headers))
	keys := make([]string, 0, len(headers))
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" {
			continue
		}
		if _, exists := lower[lk]; !exists {
			keys = append(keys, lk)
		}
		lower[lk] = strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(lower[k])
		b.WriteByte('\n')
	}
	return b.String(), strings.Join(keys, ";")
}

func awsURIEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '~' || c == '.' || (c == '/' && !encodeSlash) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func headerIgnoreCase(h map[string]string, key string) string {
	for k, v := range h {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

type s3ErrorXML struct {
	Code     string `xml:"Code"`
	Message  string `xml:"Message"`
	Endpoint string `xml:"Endpoint"`
	Bucket   string `xml:"Bucket"`
}

func parseS3Error(status int, body []byte, headers map[string]string) error {
	var e s3ErrorXML
	loc := strings.TrimSpace(headerIgnoreCase(headers, "Location"))
	if len(body) > 0 && xml.Unmarshal(body, &e) == nil && (e.Code != "" || e.Message != "" || e.Endpoint != "") {
		hint := ""
		if e.Endpoint != "" {
			hint = fmt.Sprintf("（建议 Endpoint: %s）", e.Endpoint)
		} else if loc != "" && status >= 300 && status < 400 {
			hint = fmt.Sprintf("（重定向至: %s）", loc)
		}
		if e.Message != "" {
			return fmt.Errorf("S3 错误 %d (%s): %s%s", status, e.Code, e.Message, hint)
		}
		return fmt.Errorf("S3 错误 %d (%s)%s", status, e.Code, hint)
	}
	if status >= 300 && status < 400 {
		if loc != "" {
			return fmt.Errorf("S3 重定向 %d，请检查 Region、Endpoint 或 Path-Style 设置（Location: %s）", status, loc)
		}
		return fmt.Errorf("S3 重定向 %d，请检查 Region、Endpoint 或 Path-Style 设置", status)
	}
	reqID := strings.TrimSpace(headerIgnoreCase(headers, "x-oss-request-id"))
	if reqID == "" {
		reqID = strings.TrimSpace(headerIgnoreCase(headers, "x-amz-request-id"))
	}
	summary := summarizeErrorBody(body)
	switch {
	case summary != "" && reqID != "":
		return fmt.Errorf("S3 HTTP %d (%s, RequestID: %s)", status, summary, reqID)
	case summary != "":
		return fmt.Errorf("S3 HTTP %d: %s", status, summary)
	case reqID != "":
		return fmt.Errorf("S3 HTTP %d (RequestID: %s)", status, reqID)
	default:
		return fmt.Errorf("S3 HTTP %d", status)
	}
}
