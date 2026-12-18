// Package replica implements built-in snapshot replication to S3 compatible
// object storage. It intentionally uses only the Go standard library so the
// Blogfreely binary remains the only runtime dependency.
package replica

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"blogfreely/internal/config"
)

// ErrNotFound means the requested object does not exist.
var ErrNotFound = errors.New("object not found")

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// Object is one entry in a bucket listing. Key is relative to the configured
// prefix.
type Object struct {
	Key     string
	Size    int64
	ETag    string
	ModTime time.Time
}

// S3 is a small SigV4 client supporting the operations Blogfreely needs.
type S3 struct {
	scheme       string
	host         string
	basePath     string
	bucket       string
	prefix       string
	region       string
	accessKey    string
	secretKey    string
	sessionToken string
	sse          string
	virtualHost  bool
	client       *http.Client
	now          func() time.Time
}

// NewS3 builds a client for the given configuration. Static credentials can
// come from the config file or the AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY
// environment variables.
func NewS3(cfg config.S3) (*S3, error) {
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = os.Getenv("AWS_REGION")
	}
	if region == "" {
		region = os.Getenv("AWS_DEFAULT_REGION")
	}
	if region == "" {
		region = "us-east-1"
	}
	accessKey := strings.TrimSpace(cfg.AccessKey)
	if accessKey == "" {
		accessKey = os.Getenv("AWS_ACCESS_KEY_ID")
	}
	secretKey := strings.TrimSpace(cfg.SecretKey)
	if secretKey == "" {
		secretKey = os.Getenv("AWS_SECRET_ACCESS_KEY")
	}
	if accessKey == "" || secretKey == "" {
		return nil, errors.New("s3 credentials are missing: set backup.s3.access_key/secret_key or AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY")
	}
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" {
		return nil, errors.New("s3 bucket is empty")
	}
	prefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")

	var (
		scheme   string
		host     string
		basePath string
		virtual  = cfg.VirtualHost
	)
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		scheme = "https"
		host = "s3." + region + ".amazonaws.com"
		virtual = true
	} else {
		u, err := url.Parse(endpoint)
		if err != nil {
			return nil, fmt.Errorf("s3 endpoint: %w", err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, errors.New("s3 endpoint must start with http:// or https://")
		}
		if u.Host == "" {
			return nil, errors.New("s3 endpoint has no host")
		}
		scheme = u.Scheme
		host = u.Host
		basePath = strings.TrimRight(u.EscapedPath(), "/")
	}
	if virtual && isIPHost(host) {
		return nil, errors.New("s3 virtual_host cannot be used with an IP endpoint; use path style")
	}
	if scheme == "http" && !cfg.AllowInsecure && !isLoopbackHost(host) {
		return nil, errors.New("s3 endpoint must use https; set backup.s3.allow_insecure for a trusted private network")
	}
	sse := strings.TrimSpace(cfg.ServerSideEncryption)
	if strings.EqualFold(sse, "none") {
		sse = ""
	} else if strings.EqualFold(sse, "aes256") {
		sse = "AES256"
	}
	return &S3{
		scheme:       scheme,
		host:         host,
		basePath:     basePath,
		bucket:       bucket,
		prefix:       prefix,
		region:       region,
		accessKey:    accessKey,
		secretKey:    secretKey,
		sessionToken: os.Getenv("AWS_SESSION_TOKEN"),
		sse:          sse,
		virtualHost:  virtual,
		client: &http.Client{
			Timeout: 15 * time.Minute,
		},
		now: time.Now,
	}, nil
}

func isIPHost(host string) bool {
	h := host
	if v, _, err := net.SplitHostPort(host); err == nil {
		h = v
	}
	h = strings.Trim(h, "[]")
	return net.ParseIP(h) != nil
}

func isLoopbackHost(host string) bool {
	h := host
	if v, _, err := net.SplitHostPort(host); err == nil {
		h = v
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (s *S3) fullKey(key string) string {
	key = strings.TrimLeft(key, "/")
	if s.prefix == "" {
		return key
	}
	if key == "" {
		return s.prefix + "/"
	}
	return s.prefix + "/" + key
}

func (s *S3) target(key string) (host, path string) {
	host = s.host
	path = s.basePath
	if s.virtualHost {
		host = s.bucket + "." + s.host
		path += "/" + encodeKey(key)
	} else {
		path += "/" + uriEncode(s.bucket) + "/" + encodeKey(key)
	}
	if path == "" {
		path = "/"
	}
	return host, path
}

func uriEncode(v string) string {
	const digits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(v))
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'A' && c <= 'Z',
			c >= 'a' && c <= 'z',
			c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(digits[c>>4])
			b.WriteByte(digits[c&0x0f])
		}
	}
	return b.String()
}

func encodeKey(key string) string {
	parts := strings.Split(key, "/")
	for i := range parts {
		parts[i] = uriEncode(parts[i])
	}
	return strings.Join(parts, "/")
}

func canonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		values := append([]string(nil), q[k]...)
		sort.Strings(values)
		for _, v := range values {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(uriEncode(k))
			b.WriteByte('=')
			b.WriteString(uriEncode(v))
		}
	}
	return b.String()
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(data))
	return h.Sum(nil)
}

func (s *S3) sign(req *http.Request, canonicalURI, query, payloadHash, amzDate string, extra map[string]string) {
	headers := map[string]string{
		"host":                 req.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if s.sessionToken != "" {
		headers["x-amz-security-token"] = s.sessionToken
	}
	for name, value := range extra {
		headers[strings.ToLower(name)] = value
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	var canonicalHeaders strings.Builder
	for _, name := range names {
		canonicalHeaders.WriteString(name)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(strings.TrimSpace(headers[name]))
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(names, ";")
	canonicalRequest := req.Method + "\n" + canonicalURI + "\n" + query + "\n" +
		canonicalHeaders.String() + "\n" + signedHeaders + "\n" + payloadHash

	date := amzDate[:8]
	scope := date + "/" + s.region + "/s3/aws4_request"
	sum := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := hmacSHA256([]byte("AWS4"+s.secretKey), date)
	key = hmacSHA256(key, s.region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(key, stringToSign))

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	if s.sessionToken != "" {
		req.Header.Set("x-amz-security-token", s.sessionToken)
	}
	for name, value := range extra {
		req.Header.Set(name, value)
	}
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.accessKey+"/"+scope+
		",SignedHeaders="+signedHeaders+",Signature="+signature)
}

func (s *S3) do(ctx context.Context, method, key string, query url.Values, body io.Reader, size int64, payloadHash, contentType string) (*http.Response, error) {
	if payloadHash == "" {
		payloadHash = emptySHA256
	}
	host, path := s.target(key)
	cq := canonicalQuery(query)
	amzDate := s.now().UTC().Format("20060102T150405Z")
	rawURL := s.scheme + "://" + host + path
	if cq != "" {
		rawURL += "?" + cq
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	req.Host = host
	if size >= 0 {
		req.ContentLength = size
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	var extra map[string]string
	if method == http.MethodPut && s.sse != "" {
		extra = map[string]string{"x-amz-server-side-encryption": s.sse}
	}
	s.sign(req, path, cq, payloadHash, amzDate, extra)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(data))
		if resp.StatusCode == http.StatusNotFound {
			// A missing key is normal; a missing bucket is a configuration
			// error and must not be mistaken for "no backup yet".
			if strings.Contains(msg, "NoSuchBucket") {
				return nil, fmt.Errorf("s3 %s %s: %s", method, key, msg)
			}
			return nil, ErrNotFound
		}
		if msg == "" {
			msg = resp.Status
		}
		return nil, fmt.Errorf("s3 %s %s: %s", method, key, msg)
	}
	return resp, nil
}

// Put stores data at key.
func (s *S3) Put(ctx context.Context, key string, data []byte, contentType string) error {
	sum := sha256.Sum256(data)
	resp, err := s.do(ctx, http.MethodPut, s.fullKey(key), nil,
		bytes.NewReader(data), int64(len(data)), hex.EncodeToString(sum[:]), contentType)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// PutFile uploads a file and returns its size and SHA-256.
func (s *S3) PutFile(ctx context.Context, key, path, contentType string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	closeErr := f.Close()
	if err != nil {
		return 0, "", err
	}
	if closeErr != nil {
		return 0, "", closeErr
	}
	sum := hex.EncodeToString(h.Sum(nil))
	f, err = os.Open(path)
	if err != nil {
		return 0, "", err
	}
	if contentType == "" {
		contentType = mime.TypeByExtension(filepath.Ext(path))
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	resp, err := s.do(ctx, http.MethodPut, s.fullKey(key), nil, f, size, sum, contentType)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return size, sum, nil
}

// Get reads a small object, such as the manifest, into memory.
func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	resp, err := s.do(ctx, http.MethodGet, s.fullKey(key), nil, nil, -1, emptySHA256, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// GetToFile downloads an object, verifies nothing, and returns its size and
// SHA-256. The destination is replaced atomically.
func (s *S3) GetToFile(ctx context.Context, key, dst string) (int64, string, error) {
	resp, err := s.do(ctx, http.MethodGet, s.fullKey(key), nil, nil, -1, emptySHA256, "")
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return 0, "", err
	}
	tmp := dst + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		if copyErr != nil {
			return 0, "", copyErr
		}
		if syncErr != nil {
			return 0, "", syncErr
		}
		return 0, "", closeErr
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return 0, "", err
	}
	return size, hex.EncodeToString(h.Sum(nil)), nil
}

// Head returns the size and modification time of key.
func (s *S3) Head(ctx context.Context, key string) (int64, time.Time, error) {
	resp, err := s.do(ctx, http.MethodHead, s.fullKey(key), nil, nil, -1, emptySHA256, "")
	if err != nil {
		return 0, time.Time{}, err
	}
	defer resp.Body.Close()
	var mod time.Time
	if v := resp.Header.Get("Last-Modified"); v != "" {
		mod, _ = http.ParseTime(v)
	}
	return resp.ContentLength, mod, nil
}

// Delete removes key.
func (s *S3) Delete(ctx context.Context, key string) error {
	resp, err := s.do(ctx, http.MethodDelete, s.fullKey(key), nil, nil, -1, emptySHA256, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

type listBucketResult struct {
	Contents []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		ETag         string `xml:"ETag"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

// List returns all objects under prefix (relative to the configured prefix).
func (s *S3) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	token := ""
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("prefix", s.fullKey(prefix))
		q.Set("max-keys", "1000")
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.do(ctx, http.MethodGet, "", q, nil, -1, emptySHA256, "")
		if err != nil {
			return nil, err
		}
		var result listBucketResult
		decodeErr := xml.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, decodeErr
		}
		for _, item := range result.Contents {
			rel := strings.TrimPrefix(item.Key, s.prefix)
			rel = strings.TrimPrefix(rel, "/")
			mod, _ := time.Parse(time.RFC3339, item.LastModified)
			if mod.IsZero() {
				mod, _ = http.ParseTime(item.LastModified)
			}
			etag := strings.Trim(strings.TrimSpace(item.ETag), "\"")
			out = append(out, Object{Key: rel, Size: item.Size, ETag: etag, ModTime: mod})
		}
		if !result.IsTruncated || result.NextContinuationToken == "" {
			return out, nil
		}
		token = result.NextContinuationToken
	}
}
