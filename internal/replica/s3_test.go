package replica

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"blogfreely/internal/config"
)

func TestSignMatchesAWSExample(t *testing.T) {
	client := &S3{
		region:    "us-east-1",
		accessKey: "AKIAIOSFODNN7EXAMPLE",
		secretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "examplebucket.s3.amazonaws.com"
	client.sign(req, "/", "lifecycle=", emptySHA256, "20130524T000000Z", nil)
	const want = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request," +
		"SignedHeaders=host;x-amz-content-sha256;x-amz-date," +
		"Signature=fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("authorization mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestURIEncode(t *testing.T) {
	cases := map[string]string{
		"simple":       "simple",
		"a b":          "a%20b",
		"a/b":          "a%2Fb",
		"a+b":          "a%2Bb",
		"~._-":         "~._-",
		"测试":           "%E6%B5%8B%E8%AF%95",
		"a?b=c&d":      "a%3Fb%3Dc%26d",
		"path/to/file": "path%2Fto%2Ffile",
		"100%":         "100%25",
	}
	for in, want := range cases {
		if got := uriEncode(in); got != want {
			t.Errorf("uriEncode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCanonicalQuerySortsAndEncodes(t *testing.T) {
	values := url.Values{
		"prefix":    {"a b/"},
		"max-keys":  {"10"},
		"list-type": {"2"},
	}
	got := canonicalQuery(values)
	want := "list-type=2&max-keys=10&prefix=a%20b%2F"
	if got != want {
		t.Fatalf("canonicalQuery = %q, want %q", got, want)
	}
}

func TestNewS3RequiresHTTPS(t *testing.T) {
	base := config.S3{
		Endpoint:  "http://example.com",
		Region:    "us-east-1",
		Bucket:    "bucket",
		AccessKey: "AKID",
		SecretKey: "SECRET",
	}
	if _, err := NewS3(base); err == nil {
		t.Fatal("expected error for http endpoint")
	}
	base.AllowInsecure = true
	if _, err := NewS3(base); err != nil {
		t.Fatalf("allow_insecure: %v", err)
	}
}

func TestS3MissingBucketIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>NoSuchBucket</Code><Message>missing</Message></Error>`)
	}))
	defer srv.Close()
	client, err := NewS3(config.S3{
		Endpoint: srv.URL, Bucket: "bucket", AccessKey: "AK", SecretKey: "SK",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Get(context.Background(), "manifest.json"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("missing bucket error = %v, want a configuration error", err)
	}
}

func TestS3RoundTrip(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	client, err := NewS3(config.S3{
		Endpoint:             srv.URL,
		Region:               "us-east-1",
		Bucket:               "bucket",
		Prefix:               "app",
		AccessKey:            "AKID",
		SecretKey:            "SECRET",
		ServerSideEncryption: "AES256",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := client.Put(ctx, "hello.txt", []byte("hello world"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if got := fake.lastPut.Get("x-amz-server-side-encryption"); got != "AES256" {
		t.Fatalf("server-side encryption header = %q", got)
	}
	data, err := client.Get(ctx, "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello world" {
		t.Fatalf("Get = %q", data)
	}
	objects, err := client.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 || objects[0].Key != "hello.txt" || objects[0].Size != 11 {
		t.Fatalf("List = %+v", objects)
	}
	if _, err := client.Get(ctx, "missing.txt"); err != ErrNotFound {
		t.Fatalf("missing Get error = %v, want ErrNotFound", err)
	}
	if err := client.Delete(ctx, "hello.txt"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.Head(ctx, "hello.txt"); err != ErrNotFound {
		t.Fatalf("Head after delete = %v, want ErrNotFound", err)
	}
}

type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	lastPut http.Header
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objects: map[string][]byte{}}
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
		f.list(w, r)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/bucket/")
	switch r.Method {
	case http.MethodPut:
		f.lastPut = r.Header.Clone()
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") == "" {
			http.Error(w, "missing authorization", http.StatusForbidden)
			return
		}
		sum := sha256.Sum256(data)
		if got := r.Header.Get("x-amz-content-sha256"); got != hex.EncodeToString(sum[:]) {
			http.Error(w, "payload hash mismatch", http.StatusBadRequest)
			return
		}
		f.objects[key] = data
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		data, ok := f.objects[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	case http.MethodHead:
		data, ok := f.objects[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unsupported", http.StatusMethodNotAllowed)
	}
}

func (f *fakeS3) list(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult>`)
	now := time.Now().UTC().Format(time.RFC3339)
	for key, data := range f.objects {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		sum := md5.Sum(data)
		fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>%d</Size><ETag>\"%s\"</ETag><LastModified>%s</LastModified></Contents>",
			xmlEscape(key), len(data), hex.EncodeToString(sum[:]), now)
	}
	b.WriteString(`</ListBucketResult>`)
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, b.String())
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	return r.Replace(s)
}
