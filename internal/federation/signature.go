package federation

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// SignRequest adds Date, Digest and Signature headers to req. body may be nil
// for GET requests. The signing string covers (request-target), host, date,
// digest (when present) and content-type (when present).
func SignRequest(req *http.Request, body []byte, keyID string, key *rsa.PrivateKey) error {
	req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	headers := []string{"(request-target)", "host", "date"}
	if body != nil {
		sum := sha256.Sum256(body)
		req.Header.Set("Digest", "SHA-256="+base64.StdEncoding.EncodeToString(sum[:]))
		headers = append(headers, "digest")
	}
	if ct := req.Header.Get("Content-Type"); ct != "" {
		headers = append(headers, "content-type")
	}
	signingString := buildSigningString(req, headers, "")
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hashString(signingString))
	if err != nil {
		return err
	}
	req.Header.Set("Signature", fmt.Sprintf(`keyId="%s",algorithm="rsa-sha256",headers="%s",signature="%s"`,
		keyID, strings.Join(headers, " "), base64.StdEncoding.EncodeToString(sig)))
	return nil
}

// VerifyResult describes a verified signature.
type VerifyResult struct {
	KeyID   string
	ActorID string
	Headers []string
}

// VerifyRequest checks the Digest and Signature headers. getKey resolves a
// keyId (actor URL plus fragment) to a PEM public key.
func VerifyRequest(r *http.Request, body []byte, getKey func(keyID string) (string, error)) (*VerifyResult, error) {
	sigHeader := r.Header.Get("Signature")
	if sigHeader == "" {
		return nil, errors.New("missing Signature header")
	}
	params := parseSignatureParams(sigHeader)
	keyID := params["keyId"]
	if keyID == "" {
		return nil, errors.New("missing keyId")
	}
	if params["algorithm"] != "" && params["algorithm"] != "rsa-sha256" {
		return nil, fmt.Errorf("unsupported algorithm %q", params["algorithm"])
	}
	headers := strings.Fields(params["headers"])
	if len(headers) == 0 {
		headers = []string{"(request-target)", "host", "date"}
	}
	hasDigest := false
	hasDate := false
	hasCreated := false
	hasTarget := false
	hasHost := false
	for _, h := range headers {
		switch strings.ToLower(h) {
		case "digest":
			hasDigest = true
		case "date":
			hasDate = true
		case "(created)":
			hasCreated = true
		case "(request-target)":
			hasTarget = true
		case "host":
			hasHost = true
		}
	}
	if !hasTarget || !hasHost {
		return nil, errors.New("signature must cover (request-target) and host")
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		if !hasDigest {
			return nil, errors.New("signature must cover digest for requests with a body")
		}
	}
	if hasDigest {
		if err := verifyDigest(r, body); err != nil {
			return nil, err
		}
	}
	if !hasDate && !hasCreated {
		return nil, errors.New("signature must cover date or (created)")
	}
	if hasDate {
		d, err := http.ParseTime(r.Header.Get("Date"))
		if err != nil {
			return nil, errors.New("invalid Date header")
		}
		if time.Since(d) > 12*time.Hour || time.Until(d) > 2*time.Hour {
			return nil, errors.New("date outside acceptable window")
		}
	}
	if hasCreated {
		created, err := strconv.ParseInt(params["created"], 10, 64)
		if err != nil {
			return nil, errors.New("invalid (created) value")
		}
		t := time.Unix(created, 0)
		if time.Since(t) > 12*time.Hour || time.Until(t) > 2*time.Hour {
			return nil, errors.New("(created) outside acceptable window")
		}
	}
	pemKey, err := getKey(keyID)
	if err != nil {
		return nil, fmt.Errorf("fetch key: %w", err)
	}
	pub, err := ParsePublicKey(pemKey)
	if err != nil {
		return nil, err
	}
	signingString := buildSigningString(r, headers, params["created"])
	sig, err := base64.StdEncoding.DecodeString(params["signature"])
	if err != nil {
		return nil, errors.New("bad signature encoding")
	}
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, hashString(signingString), sig); err != nil {
		return nil, errors.New("signature verification failed")
	}
	actorID := keyID
	if i := strings.Index(actorID, "#"); i >= 0 {
		actorID = actorID[:i]
	}
	return &VerifyResult{KeyID: keyID, ActorID: actorID, Headers: headers}, nil
}

func verifyDigest(r *http.Request, body []byte) error {
	digest := r.Header.Get("Digest")
	if digest == "" {
		return errors.New("missing Digest header")
	}
	algo, val, ok := strings.Cut(digest, "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(algo), "SHA-256") {
		return errors.New("unsupported digest")
	}
	want, err := base64.StdEncoding.DecodeString(strings.TrimSpace(val))
	if err != nil {
		return errors.New("bad digest encoding")
	}
	sum := sha256.Sum256(body)
	if !bytes.Equal(sum[:], want) {
		return errors.New("digest mismatch")
	}
	return nil
}

func buildSigningString(r *http.Request, headers []string, created string) string {
	var lines []string
	for _, h := range headers {
		h = strings.ToLower(strings.TrimSpace(h))
		var val string
		switch h {
		case "(request-target)":
			uri := r.URL.EscapedPath()
			if uri == "" {
				uri = "/"
			}
			if r.URL.RawQuery != "" {
				uri += "?" + r.URL.RawQuery
			}
			val = strings.ToLower(r.Method) + " " + uri
		case "(created)":
			val = created
			if val == "" {
				val = strconv.FormatInt(time.Now().Unix(), 10)
			}
		case "host":
			val = r.Host
			if val == "" {
				val = r.URL.Host
			}
		default:
			val = r.Header.Get(h)
		}
		lines = append(lines, h+": "+val)
	}
	return strings.Join(lines, "\n")
}

func hashString(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

func parseSignatureParams(s string) map[string]string {
	out := map[string]string{}
	for s != "" {
		s = strings.TrimLeft(s, " \t,")
		if s == "" {
			break
		}
		key, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		key = strings.TrimSpace(key)
		rest = strings.TrimSpace(rest)
		var val string
		if strings.HasPrefix(rest, `"`) {
			rest = rest[1:]
			var b strings.Builder
			escaped := false
			i := 0
			for ; i < len(rest); i++ {
				c := rest[i]
				if escaped {
					b.WriteByte(c)
					escaped = false
					continue
				}
				if c == '\\' {
					escaped = true
					continue
				}
				if c == '"' {
					break
				}
				b.WriteByte(c)
			}
			val = b.String()
			if i < len(rest) {
				rest = rest[i+1:]
			} else {
				rest = ""
			}
		} else {
			val, rest, _ = strings.Cut(rest, ",")
			val = strings.TrimSpace(val)
		}
		out[key] = val
		s = rest
	}
	return out
}
