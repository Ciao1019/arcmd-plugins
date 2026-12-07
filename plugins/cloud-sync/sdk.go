package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type pluginRequest struct {
	Command     string         `json:"command,omitempty"`
	Panel       string         `json:"panel,omitempty"`
	Args        map[string]any `json:"args,omitempty"`
	ActiveSpace string         `json:"activeSpace,omitempty"`
}

type pluginResponse struct {
	Markdown string         `json:"markdown,omitempty"`
	Toast    string         `json:"toast,omitempty"`
	Status   string         `json:"status,omitempty"`
	Data     map[string]any `json:"data,omitempty"`
}

type hostRequest struct {
	Op                string            `json:"op"`
	Key               string            `json:"key,omitempty"`
	SpaceID           string            `json:"spaceId,omitempty"`
	Path              string            `json:"path,omitempty"`
	ExpectedSHA256    string            `json:"expectedSha256,omitempty"`
	ModTimeUnixNano   int64             `json:"modTimeUnixNano,omitempty"`
	Method            string            `json:"method,omitempty"`
	URL               string            `json:"url,omitempty"`
	Headers           map[string]string `json:"headers,omitempty"`
	AllowInsecureHTTP bool              `json:"allowInsecureHttp,omitempty"`
	NoRedirect        bool              `json:"noRedirect,omitempty"`
}

type hostReply struct {
	OK      bool              `json:"ok"`
	Error   string            `json:"error,omitempty"`
	Code    string            `json:"code,omitempty"`
	Status  int               `json:"status,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Value   string            `json:"value,omitempty"`
	Config  map[string]any    `json:"config,omitempty"`
	Spaces  []spaceInfo       `json:"spaces,omitempty"`
	Files   []spaceFileEntry  `json:"files,omitempty"`
	File    *spaceFileMeta    `json:"file,omitempty"`
	Deleted bool              `json:"deleted,omitempty"`
}

type spaceThemeInfo struct {
	Colors       []string `json:"colors,omitempty"`
	Intensity    float64  `json:"intensity,omitempty"`
	Noise        float64  `json:"noise,omitempty"`
	Appearance   string   `json:"appearance,omitempty"`
	TimeGradient bool     `json:"timeGradient,omitempty"`
}

type spaceInfo struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	Icon            string          `json:"icon,omitempty"`
	Symbol          string          `json:"symbol,omitempty"`
	Color           string          `json:"color,omitempty"`
	Theme           *spaceThemeInfo `json:"theme,omitempty"`
	AttachmentsDir  string          `json:"attachmentsDir,omitempty"`
	PerDocAssets    bool            `json:"perDocAssets,omitempty"`
	DocSubdirAssets bool            `json:"docSubdirAssets,omitempty"`
	AssetsDirName   string          `json:"assetsDirName,omitempty"`
}

type spaceFileEntry struct {
	Path            string `json:"path"`
	Size            int64  `json:"size"`
	ModTimeUnixNano int64  `json:"modTimeUnixNano"`
	Dirty           bool   `json:"dirty,omitempty"`
}

type spaceFileMeta struct {
	Path            string `json:"path"`
	Size            int64  `json:"size"`
	ModTimeUnixNano int64  `json:"modTimeUnixNano"`
	SHA256          string `json:"sha256,omitempty"`
	Dirty           bool   `json:"dirty,omitempty"`
}

type hostError struct {
	Code    string
	Message string
}

func (e *hostError) Error() string { return e.Message }

func callHost(req hostRequest, body []byte) (hostReply, []byte, error) {
	hdr, err := json.Marshal(req)
	if err != nil {
		return hostReply{}, nil, err
	}
	frame := make([]byte, 4+len(hdr)+len(body))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(hdr)))
	copy(frame[4:], hdr)
	copy(frame[4+len(hdr):], body)

	rawReply, err := exchangeHostFrame(frame)
	if err != nil {
		return hostReply{}, nil, err
	}
	if len(rawReply) < 4 {
		return hostReply{}, nil, errors.New("truncated host reply")
	}
	rHdrLen := int(binary.BigEndian.Uint32(rawReply[:4]))
	if rHdrLen < 0 || 4+rHdrLen > len(rawReply) {
		return hostReply{}, nil, errors.New("invalid host reply header length")
	}
	var rep hostReply
	if err := json.Unmarshal(rawReply[4:4+rHdrLen], &rep); err != nil {
		return hostReply{}, nil, err
	}
	if !rep.OK {
		return rep, nil, &hostError{Code: rep.Code, Message: rep.Error}
	}
	return rep, rawReply[4+rHdrLen:], nil
}

func sdkGetConfig() (map[string]any, error) {
	rep, _, err := callHost(hostRequest{Op: "config.get"}, nil)
	if err != nil {
		return nil, err
	}
	return rep.Config, nil
}

func sdkGetSecret(key string) (string, error) {
	rep, _, err := callHost(hostRequest{Op: "secrets.get", Key: key}, nil)
	if err != nil {
		return "", err
	}
	return rep.Value, nil
}

func sdkGetState(key string) ([]byte, error) {
	_, data, err := callHost(hostRequest{Op: "state.get", Key: key}, nil)
	return data, err
}

func sdkSetState(key string, data []byte) error {
	_, _, err := callHost(hostRequest{Op: "state.set", Key: key}, data)
	return err
}

func encodeFrameBytes(header any, body []byte) ([]byte, error) {
	hdr, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 4+len(hdr)+len(body))
	binary.BigEndian.PutUint32(out[:4], uint32(len(hdr)))
	copy(out[4:], hdr)
	copy(out[4+len(hdr):], body)
	return out, nil
}

func decodeFrameBytes(frame []byte, headerOut any) ([]byte, error) {
	if len(frame) < 4 {
		return nil, errors.New("truncated frame header")
	}
	hdrLen := int(binary.BigEndian.Uint32(frame[:4]))
	if hdrLen < 0 || 4+hdrLen > len(frame) {
		return nil, errors.New("invalid frame header length")
	}
	if err := json.Unmarshal(frame[4:4+hdrLen], headerOut); err != nil {
		return nil, err
	}
	return frame[4+hdrLen:], nil
}

func encodeBatchBytes(items [][]byte) []byte {
	total := 4
	for _, it := range items {
		total += 4 + len(it)
	}
	out := make([]byte, total)
	binary.BigEndian.PutUint32(out[:4], uint32(len(items)))
	off := 4
	for _, it := range items {
		binary.BigEndian.PutUint32(out[off:off+4], uint32(len(it)))
		off += 4
		copy(out[off:off+len(it)], it)
		off += len(it)
	}
	return out
}

func decodeBatchBytes(blob []byte) ([][]byte, error) {
	if len(blob) < 4 {
		return nil, errors.New("truncated batch header")
	}
	count := int(binary.BigEndian.Uint32(blob[:4]))
	if count < 0 || count > 256 {
		return nil, fmt.Errorf("invalid batch count %d", count)
	}
	items := make([][]byte, count)
	off := 4
	for i := 0; i < count; i++ {
		if off+4 > len(blob) {
			return nil, errors.New("truncated batch item length")
		}
		n := int(binary.BigEndian.Uint32(blob[off : off+4]))
		off += 4
		if n < 0 || off+n > len(blob) {
			return nil, errors.New("invalid batch item length")
		}
		items[i] = blob[off : off+n]
		off += n
	}
	if off != len(blob) {
		return nil, errors.New("trailing bytes in batch")
	}
	return items, nil
}

func sdkSetStateBatch(items map[string][]byte) error {
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		for k, v := range items {
			return sdkSetState(k, v)
		}
	}
	type stateEntry struct {
		Key string `json:"key"`
	}
	frames := make([][]byte, 0, len(items))
	for k, v := range items {
		f, err := encodeFrameBytes(stateEntry{Key: k}, v)
		if err != nil {
			return err
		}
		frames = append(frames, f)
	}
	_, _, err := callHost(hostRequest{Op: "state.set_batch"}, encodeBatchBytes(frames))
	if err != nil {
		var he *hostError
		if errors.As(err, &he) && he.Code == "invalid_argument" && strings.Contains(he.Message, "unknown host operation") {
			for k, v := range items {
				if serr := sdkSetState(k, v); serr != nil {
					return serr
				}
			}
			return nil
		}
		return err
	}
	return nil
}

func sdkDeleteState(key string) error {
	_, _, err := callHost(hostRequest{Op: "state.delete", Key: key}, nil)
	return err
}

func sdkListSpaces() ([]spaceInfo, error) {
	rep, _, err := callHost(hostRequest{Op: "spaces.list"}, nil)
	return rep.Spaces, err
}

func sdkListFiles(spaceID string) ([]spaceFileEntry, error) {
	rep, _, err := callHost(hostRequest{Op: "space.list_files", SpaceID: spaceID}, nil)
	return rep.Files, err
}

func sdkReadFile(spaceID, rel string) ([]byte, spaceFileMeta, error) {
	rep, data, err := callHost(hostRequest{Op: "space.read_file", SpaceID: spaceID, Path: rel}, nil)
	if err != nil {
		return nil, spaceFileMeta{}, err
	}
	if rep.File == nil {
		return data, spaceFileMeta{Path: rel}, nil
	}
	return data, *rep.File, nil
}

func sdkWriteFile(spaceID, rel string, data []byte, expectedSHA string, modTimeNano int64) (spaceFileMeta, error) {
	rep, _, err := callHost(hostRequest{
		Op:              "space.write_file",
		SpaceID:         spaceID,
		Path:            rel,
		ExpectedSHA256:  expectedSHA,
		ModTimeUnixNano: modTimeNano,
	}, data)
	if err != nil {
		return spaceFileMeta{}, err
	}
	if rep.File == nil {
		return spaceFileMeta{Path: rel}, nil
	}
	return *rep.File, nil
}

func sdkWriteConflict(spaceID, rel string, data []byte) (spaceFileMeta, error) {
	rep, _, err := callHost(hostRequest{
		Op:      "space.write_conflict",
		SpaceID: spaceID,
		Path:    rel,
	}, data)
	if err != nil {
		return spaceFileMeta{}, err
	}
	if rep.File == nil {
		return spaceFileMeta{Path: rel}, nil
	}
	return *rep.File, nil
}

func sdkDeleteFile(spaceID, rel, expectedSHA string) error {
	_, _, err := callHost(hostRequest{
		Op:             "space.delete_file",
		SpaceID:        spaceID,
		Path:           rel,
		ExpectedSHA256: expectedSHA,
	}, nil)
	return err
}

type httpResponse struct {
	Status  int
	Headers map[string]string
	Body    []byte
}

type httpBatchRequest struct {
	Method            string
	URL               string
	Headers           map[string]string
	Body              []byte
	AllowInsecureHTTP bool
	NoRedirect        bool
}

type httpBatchResult struct {
	Resp httpResponse
	Err  error
}

func sdkDoHTTP(method, rawURL string, headers map[string]string, body []byte, allowInsecure bool) (httpResponse, error) {
	return sdkDoHTTPEx(method, rawURL, headers, body, allowInsecure, false)
}

func sdkDoHTTPEx(method, rawURL string, headers map[string]string, body []byte, allowInsecure, noRedirect bool) (httpResponse, error) {
	rep, respBody, err := callHost(hostRequest{
		Op:                "http.request",
		Method:            method,
		URL:               rawURL,
		Headers:           headers,
		AllowInsecureHTTP: allowInsecure,
		NoRedirect:        noRedirect,
	}, body)
	if err != nil {
		return httpResponse{}, fmt.Errorf("%s %s: %w", method, rawURL, err)
	}
	return httpResponse{
		Status:  rep.Status,
		Headers: rep.Headers,
		Body:    respBody,
	}, nil
}

func sdkDoHTTPBatch(reqs []httpBatchRequest) ([]httpBatchResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	if len(reqs) == 1 {
		resp, err := sdkDoHTTPEx(reqs[0].Method, reqs[0].URL, reqs[0].Headers, reqs[0].Body, reqs[0].AllowInsecureHTTP, reqs[0].NoRedirect)
		return []httpBatchResult{{Resp: resp, Err: err}}, nil
	}
	frames := make([][]byte, len(reqs))
	for i, r := range reqs {
		f, err := encodeFrameBytes(hostRequest{
			Op:                "http.request",
			Method:            r.Method,
			URL:               r.URL,
			Headers:           r.Headers,
			AllowInsecureHTTP: r.AllowInsecureHTTP,
			NoRedirect:        r.NoRedirect,
		}, r.Body)
		if err != nil {
			return nil, err
		}
		frames[i] = f
	}
	_, rawBatch, err := callHost(hostRequest{Op: "http.batch"}, encodeBatchBytes(frames))
	if err != nil {
		var he *hostError
		if errors.As(err, &he) && he.Code == "invalid_argument" && strings.Contains(he.Message, "unknown host operation") {
			out := make([]httpBatchResult, len(reqs))
			for i, r := range reqs {
				resp, serr := sdkDoHTTPEx(r.Method, r.URL, r.Headers, r.Body, r.AllowInsecureHTTP, r.NoRedirect)
				out[i] = httpBatchResult{Resp: resp, Err: serr}
			}
			return out, nil
		}
		return nil, err
	}
	replyFrames, err := decodeBatchBytes(rawBatch)
	if err != nil {
		return nil, err
	}
	if len(replyFrames) != len(reqs) {
		return nil, fmt.Errorf("http.batch reply count %d != %d", len(replyFrames), len(reqs))
	}
	out := make([]httpBatchResult, len(reqs))
	for i, rf := range replyFrames {
		var rep hostReply
		rbody, derr := decodeFrameBytes(rf, &rep)
		if derr != nil {
			out[i] = httpBatchResult{Err: derr}
			continue
		}
		if !rep.OK {
			out[i] = httpBatchResult{Err: fmt.Errorf("%s %s: %w", reqs[i].Method, reqs[i].URL, &hostError{Code: rep.Code, Message: rep.Error})}
			continue
		}
		out[i] = httpBatchResult{
			Resp: httpResponse{
				Status:  rep.Status,
				Headers: rep.Headers,
				Body:    rbody,
			},
		}
	}
	return out, nil
}
