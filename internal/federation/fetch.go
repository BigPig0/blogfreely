package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Actor is the subset of an ActivityPub actor document we need.
type Actor struct {
	ID                string `json:"id"`
	Type              string `json:"type"`
	PreferredUsername string `json:"preferredUsername"`
	Name              string `json:"name"`
	Summary           string `json:"summary"`
	URL               string `json:"url"`
	Inbox             string `json:"inbox"`
	Outbox            string `json:"outbox"`
	Followers         string `json:"followers"`
	Following         string `json:"following"`
	PublicKey         struct {
		ID           string `json:"id"`
		Owner        string `json:"owner"`
		PublicKeyPEM string `json:"publicKeyPem"`
	} `json:"publicKey"`
	Endpoints struct {
		SharedInbox string `json:"sharedInbox"`
	} `json:"endpoints"`
}

// Fetcher retrieves remote ActivityPub documents with an SSRF-safe client
// and a short-lived in-memory cache.
type Fetcher struct {
	client *http.Client
	ua     string
	mu     sync.Mutex
	cache  map[string]cacheEntry
}

type cacheEntry struct {
	actor   *Actor
	expires time.Time
}

// NewSafeClient returns an HTTP client that refuses private network targets.
// It is used for both fetching actors and delivering activities.
func NewSafeClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           safeDialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          20,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
		},
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "https" {
				return errors.New("redirect to non-https URL")
			}
			return nil
		},
	}
}

func NewFetcher(userAgent string) *Fetcher {
	return &Fetcher{
		client: NewSafeClient(),
		ua:     userAgent,
		cache:  make(map[string]cacheEntry),
	}
}

// Actor fetches and caches an actor document.
func (f *Fetcher) Actor(ctx context.Context, actorURL string) (*Actor, error) {
	u, err := url.Parse(actorURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, errors.New("invalid actor URL")
	}
	f.mu.Lock()
	if e, ok := f.cache[actorURL]; ok && time.Now().Before(e.expires) {
		a := e.actor
		f.mu.Unlock()
		return a, nil
	}
	f.mu.Unlock()

	var a Actor
	if err := f.getJSON(ctx, actorURL, &a); err != nil {
		return nil, err
	}
	if a.ID == "" || a.Inbox == "" || a.PublicKey.PublicKeyPEM == "" {
		return nil, errors.New("incomplete actor document")
	}
	if a.PublicKey.Owner != "" && a.PublicKey.Owner != a.ID {
		return nil, errors.New("public key owner mismatch")
	}
	f.mu.Lock()
	f.cache[actorURL] = cacheEntry{actor: &a, expires: time.Now().Add(30 * time.Minute)}
	if len(f.cache) > 2000 {
		for k, v := range f.cache {
			if time.Now().After(v.expires) {
				delete(f.cache, k)
			}
		}
	}
	f.mu.Unlock()
	return &a, nil
}

// PublicKey resolves a keyId such as https://host/users/x#main-key.
func (f *Fetcher) PublicKey(ctx context.Context, keyID string) (string, error) {
	actorURL := keyID
	if i := strings.Index(actorURL, "#"); i >= 0 {
		actorURL = actorURL[:i]
	}
	a, err := f.Actor(ctx, actorURL)
	if err != nil {
		return "", err
	}
	if a.PublicKey.ID != "" && a.PublicKey.ID != keyID {
		return "", errors.New("key id does not match actor")
	}
	return a.PublicKey.PublicKeyPEM, nil
}

func (f *Fetcher) getJSON(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/activity+json, application/ld+json; profile=\"https://www.w3.org/ns/activitystreams\", application/json")
	req.Header.Set("User-Agent", f.ua)
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("remote returned %s", resp.Status)
	}
	limited := io.LimitReader(resp.Body, 2<<20)
	dec := json.NewDecoder(limited)
	return dec.Decode(out)
}

func safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if !isPublicIP(ip.IP) {
			continue
		}
		d := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		return d.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
	}
	return nil, errors.New("host resolves only to private addresses")
}

func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	// 100.64.0.0/10 (carrier-grade NAT) is not covered by IsPrivate.
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
		return false
	}
	return true
}
