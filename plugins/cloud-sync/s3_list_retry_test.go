package main

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

const dnsLookupError = "dial tcp: lookup bucket.s3.example: no such host"

func TestS3ListRetriesDNSOnFailedPage(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	c := testS3(t)
	c.pathStyle = false
	var waits []time.Duration
	c.sleep = func(d time.Duration) { waits = append(waits, d) }
	var tokens []string
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		u, err := url.Parse(req.URL)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		if req.Method != http.MethodGet || u.Hostname() != "bucket.s3.example" || q.Get("list-type") != "2" || q.Get("prefix") != "root/Work/" {
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		tokens = append(tokens, q.Get("continuation-token"))
		var page string
		switch len(tokens) {
		case 1:
			page = "<IsTruncated>true</IsTruncated><NextContinuationToken>a+b</NextContinuationToken><Contents><Key>root/Work/first.md</Key></Contents>"
		case 2, 3:
			return hostReply{}, nil, &url.Error{Op: "Get", URL: req.URL, Err: errors.New(dnsLookupError)}
		case 4:
			page = "<Contents><Key>root/Work/last.md</Key></Contents>"
		default:
			t.Fatal("listing continued after the final page")
		}
		return hostReply{OK: true, Status: http.StatusOK}, []byte("<ListBucketResult>" + page + "</ListBucketResult>"), nil
	}
	files, err := c.List("Work")
	if err != nil || len(files) != 2 || files[0].Path != "first.md" || files[1].Path != "last.md" ||
		!slices.Equal(tokens, []string{"", "a+b", "a+b", "a+b"}) ||
		!slices.Equal(waits, []time.Duration{2 * time.Second, 4 * time.Second}) {
		t.Fatalf("files=%v tokens=%v waits=%v err=%v", files, tokens, waits, err)
	}
}

func TestS3ListLimitsDNSRetries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reply     hostReply
		wantErr   string
		wantCalls int
	}{
		{"no such host", hostReply{Code: "network_error", Error: dnsLookupError}, dnsLookupError, 3},
		{"DNS timeout", hostReply{Code: "network_error", Error: "dial tcp: lookup s3.example on 192.0.2.1:53: i/o timeout"}, "i/o timeout", 3},
		{"DNS server failure", hostReply{Code: "network_error", Error: "lookup s3.example: server misbehaving"}, "server misbehaving", 3},
		{"canceled lookup", hostReply{Code: "network_error", Error: "dial tcp: lookup s3.example: operation was canceled"}, "canceled", 1},
		{"non-DNS timeout", hostReply{Code: "network_error", Error: "read tcp: i/o timeout"}, "i/o timeout", 1},
		{"not a network error", hostReply{Code: "invalid_argument", Error: dnsLookupError}, dnsLookupError, 1},
		{"access denied", hostReply{OK: true, Status: http.StatusForbidden}, "403", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newMockHostEnv()
			env.attach(t)
			c := testS3(t)
			calls, waits := 0, 0
			c.sleep = func(time.Duration) { waits++ }
			env.httpFn = func(hostRequest, []byte) (hostReply, []byte, error) {
				calls++
				return tc.reply, nil, nil
			}
			files, err := c.List("Work")
			if files != nil || err == nil || !strings.Contains(err.Error(), tc.wantErr) || calls != tc.wantCalls || waits != calls-1 {
				t.Fatalf("files=%v calls=%d waits=%d err=%v", files, calls, waits, err)
			}
		})
	}
}

func TestS3DNSDoesNotRepeatWrites(t *testing.T) {
	env := newMockHostEnv()
	env.attach(t)
	c := testS3(t)
	c.sleep = func(time.Duration) { t.Fatal("unexpected retry delay") }
	var methods []string
	env.httpFn = func(req hostRequest, _ []byte) (hostReply, []byte, error) {
		methods = append(methods, req.Method)
		return hostReply{}, nil, errors.New(dnsLookupError)
	}
	if _, err := c.Put("Work", "notes.md", []byte("text")); err == nil {
		t.Fatal("expected upload to fail")
	}
	if err := c.Delete("Work", "notes.md"); err == nil {
		t.Fatal("expected deletion to fail")
	}
	if !slices.Equal(methods, []string{http.MethodPut, http.MethodDelete}) {
		t.Fatalf("unexpected requests: %v", methods)
	}
}
