// Package sigv4 signs and canonicalizes S3 requests (AWS Signature Version
// 4), shared by the remote tier's client and its test store.
package sigv4

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Sign computes an AWS Signature Version 4 for service s3. canonicalURI and
// rawQuery must already be in canonical (escaped, sorted) form; signed names
// the headers covered, host included. It returns the signature and scope.
func Sign(method, canonicalURI, rawQuery, host string, hdr http.Header, signed []string, payloadHash, region, secret string, now time.Time) (string, string) {
	names := SortedLower(signed)
	var ch strings.Builder
	for _, n := range names {
		v := hdr.Get(n)
		if n == "host" {
			v = host
		}
		ch.WriteString(n + ":" + strings.Join(strings.Fields(v), " ") + "\n")
	}
	canonical := strings.Join([]string{method, canonicalURI, rawQuery, ch.String(), strings.Join(names, ";"), payloadHash}, "\n")
	date := now.Format("20060102")
	scope := date + "/" + region + "/s3/aws4_request"
	h := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + now.Format("20060102T150405Z") + "\n" + scope + "\n" + hex.EncodeToString(h[:])
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	return hex.EncodeToString(hmacSHA256(k, toSign)), scope
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func SortedLower(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strings.ToLower(n)
	}
	sort.Strings(out)
	return out
}

// EscapePath URI-encodes a path as SigV4 canonicalizes it for S3: every
// byte but the unreserved set and '/' as %XX (upper case).
func EscapePath(p string) string { return escape(p, true) }

func escape(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.' || ch == '~' || (keepSlash && ch == '/') {
			b.WriteByte(ch)
			continue
		}
		b.WriteString("%" + strings.ToUpper(strconv.FormatUint(uint64(ch)>>4, 16)) + strings.ToUpper(strconv.FormatUint(uint64(ch)&15, 16)))
	}
	return b.String()
}

// CanonicalQuery is the SigV4 canonical query string (sorted, escaped).
func CanonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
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
			parts = append(parts, escape(k, false)+"="+escape(v, false))
		}
	}
	return strings.Join(parts, "&")
}
