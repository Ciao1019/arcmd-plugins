// ArcSync serves one ArcMD account and its spaces over the official plugin's
// WebDAV transport. TLS termination belongs to the user's reverse proxy.
package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode"
)

func handler(store *storage, username, password string) (http.Handler, error) {
	if username == "" || strings.Contains(username, ":") || strings.IndexFunc(username, unicode.IsSpace) >= 0 ||
		password == "" || password != strings.TrimSpace(password) || password == "CHANGE_ME" ||
		strings.IndexFunc(username+password, unicode.IsControl) >= 0 {
		return nil, errors.New("set valid ARCSYNC_USERNAME and ARCSYNC_PASSWORD before starting ArcSync")
	}
	want := sha256.Sum256([]byte(username + ":" + password))
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, davPrefix) {
			http.NotFound(w, r)
			return
		}
		user, secret, ok := r.BasicAuth()
		got := sha256.Sum256([]byte(user + ":" + secret))
		if !ok || len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="ArcSync", charset="UTF-8"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		serveDAV(w, r, store)
	})
	return http.NewCrossOriginProtection().Handler(h), nil
}

func run() error {
	dir := cmp.Or(os.Getenv("ARCSYNC_DATA"), "data")
	addr := cmp.Or(os.Getenv("ARCSYNC_ADDR"), "127.0.0.1:8080")
	store, err := openStorage(dir)
	if err != nil {
		return err
	}
	defer store.Close()
	h, err := handler(store, os.Getenv("ARCSYNC_USERNAME"), os.Getenv("ARCSYNC_PASSWORD"))
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr: addr, Handler: h,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 5 * time.Minute, WriteTimeout: 6 * time.Minute,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10,
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		log.Printf("ArcSync listening on %s/dav/", addr)
		done <- server.ListenAndServe()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		return server.Shutdown(shutdown)
	}
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
