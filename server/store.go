package main

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
)

type entry struct {
	fs.FileInfo
	Path string
	ETag string
}

type storage struct {
	root *os.Root
	// Every mutation publishes under mu. Readers can hash or enumerate
	// concurrently, and serve open file descriptors outside the lock.
	mu      sync.RWMutex
	tags    sync.Map // path -> entry
	uploads chan struct{}
}

func openStorage(dir string) (*storage, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	// Limit simultaneous temporary files, allowing the client's six-way batches.
	return &storage{root: root, uploads: make(chan struct{}, 8)}, nil
}

func (s *storage) Close() error { return s.root.Close() }

// os.Root ensures containment. Reject aliases inside the mount too. DAV paths
// have already been validated, so each slash delimits a clean parent path.
func (s *storage) stat(name string) (fs.FileInfo, error) {
	if name == "" {
		return s.root.Stat(".")
	}
	var info fs.FileInfo
	var err error
	end := -1
	for part := range strings.SplitSeq(name, "/") {
		end += 1 + len(part)
		info, err = s.root.Lstat(name[:end])
		if err != nil {
			return nil, err
		}
		if !info.IsDir() && (end != len(name) || !info.Mode().IsRegular()) {
			return nil, statusError(403)
		}
	}
	return info, nil
}

// An upload computes its own digest before publication. Cold GETs hash via the
// descriptor that will serve the response, without moving its read offset.
func (s *storage) describe(name string, info fs.FileInfo, f *os.File) (entry, error) {
	e := entry{Path: name, FileInfo: info}
	if e.IsDir() {
		return e, nil
	}
	if val, ok := s.tags.Load(name); ok {
		c := val.(entry)
		if c.Size() == info.Size() && c.ModTime().Equal(info.ModTime()) && os.SameFile(c.FileInfo, info) {
			return c, nil
		}
	}
	if f == nil {
		var err error
		f, err = s.root.Open(name)
		if err != nil {
			return entry{}, err
		}
		defer f.Close()
	}
	hash := sha256.New()
	if _, err := io.CopyN(hash, io.NewSectionReader(f, 0, e.Size()), e.Size()); err != nil {
		return entry{}, err
	}
	e.ETag = fmt.Sprintf(`"%x"`, hash.Sum(nil))
	s.tags.Store(name, e)
	return e, nil
}

func (s *storage) list(name string, children bool) ([]entry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	info, err := s.stat(name)
	if err != nil {
		return nil, err
	}
	e, err := s.describe(name, info, nil)
	if err != nil {
		return nil, err
	}
	if !children || !e.IsDir() {
		return []entry{e}, nil
	}
	items, err := fs.ReadDir(s.root.FS(), path.Clean(name))
	if err != nil {
		return nil, err
	}
	entries := make([]entry, 1, len(items)+1)
	entries[0] = e
	for _, child := range items {
		if name == "" && child.Name() != "ArcMD" {
			continue
		}
		info, err := child.Info()
		if err != nil {
			// A partial listing or a parent 404 propagates spurious deletions.
			return nil, statusError(409)
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		item, err := s.describe(path.Join(name, child.Name()), info, nil)
		if err != nil {
			return nil, statusError(409)
		}
		entries = append(entries, item)
	}
	return entries, nil
}

func (s *storage) open(name string) (entry, *os.File, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	info, err := s.stat(name)
	if err != nil {
		return entry{}, nil, err
	}
	if info.IsDir() {
		return entry{}, nil, statusError(405)
	}
	f, err := s.root.Open(name)
	if err != nil {
		return entry{}, nil, err
	}
	item, err := s.describe(name, info, f)
	if err != nil {
		f.Close()
		return entry{}, nil, err
	}
	return item, f, nil
}

// Stage outside the visible ArcMD tree but on the same filesystem. Reject
// incomplete uploads before they can replace a previously committed file.
func (s *storage) stage(tmp string, r *http.Request) (string, error) {
	f, err := s.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), r.Body)
	if err == nil && r.ContentLength >= 0 && n != r.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		s.root.Remove(tmp)
		return "", err
	}
	return fmt.Sprintf(`"%x"`, h.Sum(nil)), nil
}

func (s *storage) change(name string, r *http.Request) (entry, int, error) {
	var tmp, tag string
	if r.Method == http.MethodPut {
		select {
		case s.uploads <- struct{}{}:
			defer func() { <-s.uploads }()
		case <-r.Context().Done():
			return entry{}, 0, r.Context().Err()
		}
		tmp = ".upload-" + rand.Text()
		var err error
		tag, err = s.stage(tmp, r)
		if err != nil {
			return entry{}, 0, err
		}
		defer s.root.Remove(tmp)
	}

	// Check the current revision and publish in one critical section.
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := s.stat(name)
	exists := err == nil
	if !exists && !errors.Is(err, fs.ErrNotExist) {
		return entry{}, 0, err
	}
	old := entry{FileInfo: info}
	if exists && (r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "") {
		old, err = s.describe(name, info, nil)
		if err != nil {
			return entry{}, 0, err
		}
	}
	if !davAllowed(r, old) {
		return entry{}, 0, statusError(412)
	}
	if exists && (old.IsDir() || r.Method == "MKCOL") {
		return entry{}, 0, statusError(405)
	}
	switch r.Method {
	case http.MethodDelete:
		if !exists {
			return entry{}, 0, statusError(404)
		}
		s.tags.Delete(name)
		return entry{}, 204, s.root.Remove(name)
	case "MKCOL":
		err = s.root.Mkdir(name, 0700)
	case http.MethodPut:
		err = s.root.Rename(tmp, name)
	default:
		return entry{}, 0, statusError(405)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return entry{}, 0, statusError(409)
	}
	if err != nil {
		return entry{}, 0, err
	}
	info, err = s.root.Stat(name)
	if err != nil {
		return entry{}, 0, err
	}
	item := entry{Path: name, FileInfo: info, ETag: tag}
	if tag != "" {
		s.tags.Store(name, item)
	}
	status := 201
	if exists {
		status = 204
	}
	return item, status, nil
}
