// Package alibaba reads an Alibaba Cloud Model Studio Token Plan's Credits
// through the official OpenAPI, GetSubscriptionSeatDetails
// (https://www.alibabacloud.com/help/en/model-studio/get-subscription-seat-details),
// signed with an AccessKey by the V3 signature (ACS3-HMAC-SHA256,
// https://www.alibabacloud.com/help/en/sdk/product-overview/v3-request-structure-and-signature).
// The AccessKey should belong to a RAM user allowed only
// modelstudio:GetSubscriptionSeatDetails. It is never logged.
package alibaba

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Algorithm is the V3 signature's name.
const Algorithm = "ACS3-HMAC-SHA256"

// EmptyHash is the SHA-256 of an empty body.
const EmptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func hexSHA256(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// percentEncode is RFC 3986 encoding: unreserved characters stay, a space
// is %20 and * is %2A.
func percentEncode(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// canonicalQuery sorts the parameters by name and encodes them.
func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, percentEncode(k)+"="+percentEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

// canonicalURI encodes each path segment, keeping the slashes.
func canonicalURI(path string) string {
	if path == "" {
		return "/"
	}
	segs := strings.Split(path, "/")
	for i, s := range segs {
		segs[i] = percentEncode(s)
	}
	return strings.Join(segs, "/")
}

// signedRequest is what the signature covers.
type signedRequest struct {
	Method  string
	Path    string
	Query   url.Values
	Headers map[string]string // lower-case names: host and the x-acs-* headers
	Payload string            // hex SHA-256 of the body
}

func (s signedRequest) names() []string {
	var names []string
	for k := range s.Headers {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func (s signedRequest) canonical() string {
	names := s.names()
	var hdr strings.Builder
	for _, k := range names {
		hdr.WriteString(k + ":" + strings.TrimSpace(s.Headers[k]) + "\n")
	}
	return strings.Join([]string{s.Method, canonicalURI(s.Path), canonicalQuery(s.Query), hdr.String(),
		strings.Join(names, ";"), s.Payload}, "\n")
}

// signature is the lower-case hex signature of the request.
func (s signedRequest) signature(secret string) string {
	toSign := Algorithm + "\n" + hexSHA256([]byte(s.canonical()))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(toSign))
	return hex.EncodeToString(mac.Sum(nil))
}

// authorization is the Authorization header's value.
func (s signedRequest) authorization(keyID, secret string) string {
	return Algorithm + " Credential=" + keyID + ",SignedHeaders=" + strings.Join(s.names(), ";") +
		",Signature=" + s.signature(secret)
}

// acsDate is the x-acs-date format.
func acsDate(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

func nonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
