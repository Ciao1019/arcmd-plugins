package main

import (
	"errors"
	"path"
	"strings"
)

var errRemoteNotFound = errors.New("remote object not found")

// RemoteObject describes one file on the remote S3 or WebDAV storage.
type RemoteObject struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	ETag        string `json:"etag,omitempty"`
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
	List(prefix string) ([]RemoteObject, error)
	Get(prefix, rel string) ([]byte, RemoteObject, error)
	Put(prefix, rel string, data []byte) (RemoteObject, error)
	Delete(prefix, rel string) error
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
	v = strings.TrimPrefix(v, "W/")
	v = strings.TrimPrefix(v, "w/")
	return strings.Trim(v, `"`)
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
