// Package remotepages keeps the chunks of routed record-store files in an
// S3-compatible object store (Cloudflare R2), behind the native host I/O's
// remote tier (flatsqlrt/hostio_native.c, stack #3224). The node's local
// files stay authoritative; the object store trails them (write-behind) and
// gives back chunks the local cache evicted. CONNECTORS ONLY: it moves bytes
// by path and offset and never looks inside them.
package remotepages

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/remotepages/sigv4"
)

// Errors of the object store, as callers act on them.
var (
	// ErrNotFound: 404 (no such key).
	ErrNotFound = errors.New("remotepages: no such object")
	// ErrPrecondition: 412 (an If-Match or If-None-Match did not hold).
	ErrPrecondition = errors.New("remotepages: precondition failed")
	// ErrUnavailable: the store did not answer, or answered 5xx, on every attempt.
	ErrUnavailable = errors.New("remotepages: the object store is unavailable")
)

// Secret is a credential that formats as [redacted] under every verb.
type Secret string

func (Secret) String() string                { return "[redacted]" }
func (Secret) GoString() string              { return "[redacted]" }
func (Secret) Format(f fmt.State, verb rune) { _, _ = io.WriteString(f, "[redacted]") }
func (Secret) MarshalText() ([]byte, error)  { return []byte("[redacted]"), nil }
func (s Secret) reveal() string              { return string(s) }

// Credentials sign requests: an access key id and its secret.
type Credentials struct {
	AccessKeyID string
	Secret      Secret
}

// Client is a minimal S3 client over net/http, signing with AWS Signature
// Version 4 and addressing objects path-style (<endpoint>/<bucket>/<key>),
// which R2 accepts. It retries an unanswered request and a 5xx a bounded
// number of times; every other answer is returned as it is.
type Client struct {
	Endpoint string // https://<account>.r2.cloudflarestorage.com, or a test server
	Region   string // "auto" for R2
	Bucket   string
	Creds    func() (Credentials, error)
	HTTP     *http.Client
	Attempts int // per request (default 3)

	Stats ClientStats
}

// ClientStats counts what the client sent and received.
type ClientStats struct {
	Puts, PutBytes, Gets, GetBytes, Heads, Deletes, Lists, Failures atomic.Int64
}

// Cond is a PUT's condition: at most one of IfMatch (an ETag) and
// IfNoneMatch ("*": only if absent).
type Cond struct {
	IfMatch     string
	IfNoneMatch string
}

// Object is one listed key.
type Object struct {
	Key  string
	Size int64
	ETag string
}

func (c *Client) attempts() int {
	if c.Attempts > 0 {
		return c.Attempts
	}
	return 3
}

// Put stores body at key and returns its ETag.
func (c *Client) Put(ctx context.Context, key string, body []byte, cond Cond) (string, error) {
	hdr := http.Header{}
	if cond.IfMatch != "" {
		hdr.Set("If-Match", cond.IfMatch)
	}
	if cond.IfNoneMatch != "" {
		hdr.Set("If-None-Match", cond.IfNoneMatch)
	}
	resp, data, err := c.do(ctx, http.MethodPut, key, nil, hdr, body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode/100 != 2 {
		return "", statusError(http.MethodPut, key, resp.StatusCode, data)
	}
	c.Stats.Puts.Add(1)
	c.Stats.PutBytes.Add(int64(len(body)))
	return resp.Header.Get("ETag"), nil
}

// Get reads key (n < 0: the whole object, else [off, off+n)).
func (c *Client) Get(ctx context.Context, key string, off, n int64) ([]byte, string, error) {
	hdr := http.Header{}
	if n >= 0 {
		hdr.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
	}
	resp, data, err := c.do(ctx, http.MethodGet, key, nil, hdr, nil)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, "", statusError(http.MethodGet, key, resp.StatusCode, data)
	}
	c.Stats.Gets.Add(1)
	c.Stats.GetBytes.Add(int64(len(data)))
	return data, resp.Header.Get("ETag"), nil
}

// Head reads key's size and ETag.
func (c *Client) Head(ctx context.Context, key string) (int64, string, error) {
	resp, data, err := c.do(ctx, http.MethodHead, key, nil, nil, nil)
	if err != nil {
		return 0, "", err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, "", statusError(http.MethodHead, key, resp.StatusCode, data)
	}
	c.Stats.Heads.Add(1)
	return resp.ContentLength, resp.Header.Get("ETag"), nil
}

// Delete removes key (a missing key is not an error, as in S3).
func (c *Client) Delete(ctx context.Context, key string) error {
	resp, data, err := c.do(ctx, http.MethodDelete, key, nil, nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return statusError(http.MethodDelete, key, resp.StatusCode, data)
	}
	c.Stats.Deletes.Add(1)
	return nil
}

type listResult struct {
	Contents []struct {
		Key  string `xml:"Key"`
		Size int64  `xml:"Size"`
		ETag string `xml:"ETag"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

// List returns every key under prefix (ListObjectsV2, all pages).
func (c *Client) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, data, err := c.do(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, statusError("LIST", prefix, resp.StatusCode, data)
		}
		c.Stats.Lists.Add(1)
		var r listResult
		if err := xml.Unmarshal(data, &r); err != nil {
			return nil, fmt.Errorf("remotepages: list %s: %w", prefix, err)
		}
		for _, o := range r.Contents {
			out = append(out, Object{Key: o.Key, Size: o.Size, ETag: o.ETag})
		}
		if !r.IsTruncated || r.NextContinuationToken == "" {
			return out, nil
		}
		token = r.NextContinuationToken
	}
}

func statusError(method, key string, status int, body []byte) error {
	switch status {
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s %s", ErrNotFound, method, key)
	case http.StatusPreconditionFailed:
		return fmt.Errorf("%w: %s %s", ErrPrecondition, method, key)
	}
	if len(body) > 200 {
		body = body[:200]
	}
	return fmt.Errorf("remotepages: %s %s: HTTP %d %s", method, key, status, bytes.TrimSpace(body))
}

// do sends one signed request, retrying an unanswered one and a 5xx.
func (c *Client) do(ctx context.Context, method, key string, query url.Values, hdr http.Header, body []byte) (*http.Response, []byte, error) {
	creds, err := c.Creds()
	if err != nil {
		return nil, nil, fmt.Errorf("remotepages: credentials: %w", err)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	var last error
	for attempt := 0; attempt < c.attempts(); attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, nil, fmt.Errorf("%w: %v", ErrUnavailable, ctx.Err())
			case <-time.After(time.Duration(attempt) * 200 * time.Millisecond):
			}
		}
		req, err := c.request(ctx, method, key, query, hdr, body, creds, time.Now().UTC())
		if err != nil {
			return nil, nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			last = err
			c.Stats.Failures.Add(1)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		data, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr != nil {
			last = rerr
			c.Stats.Failures.Add(1)
			continue
		}
		if resp.StatusCode >= 500 {
			last = fmt.Errorf("HTTP %d", resp.StatusCode)
			c.Stats.Failures.Add(1)
			continue
		}
		return resp, data, nil
	}
	return nil, nil, fmt.Errorf("%w: %s %s: %v", ErrUnavailable, method, key, last)
}

// request builds a signed request. Only host, x-amz-content-sha256 and
// x-amz-date (and Range when set) are signed; conditions travel unsigned.
func (c *Client) request(ctx context.Context, method, key string, query url.Values, hdr http.Header, body []byte,
	creds Credentials, now time.Time) (*http.Request, error) {
	base, err := url.Parse(strings.TrimRight(c.Endpoint, "/"))
	if err != nil {
		return nil, fmt.Errorf("remotepages: endpoint: %w", err)
	}
	path := "/" + c.Bucket
	if key != "" {
		path += "/" + key
	}
	escaped := sigv4.EscapePath(path)
	u := *base
	u.Path = base.Path + path
	u.RawPath = base.Path + escaped
	u.RawQuery = sigv4.CanonicalQuery(query)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	req.Header.Set("x-amz-content-sha256", payload)
	req.Header.Set("x-amz-date", now.Format("20060102T150405Z"))
	signed := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	if req.Header.Get("Range") != "" {
		signed = append(signed, "range")
	}
	sig, scope := sigv4.Sign(method, base.Path+escaped, u.RawQuery, u.Host, req.Header, signed, payload, c.Region, creds.Secret.reveal(), now)
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		creds.AccessKeyID, scope, strings.Join(sigv4.SortedLower(signed), ";"), sig))
	return req, nil
}
