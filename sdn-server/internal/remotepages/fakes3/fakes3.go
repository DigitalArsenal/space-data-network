// Package fakes3 is an in-memory S3-compatible server for end-to-end tests
// of the remote tier (stack #3224): PUT (If-Match / If-None-Match), GET with
// a byte range, HEAD, DELETE and ListObjectsV2, each request's AWS Signature
// Version 4 checked against one access key, and faults a test switches on:
// latency, 5xx answers, dropped connections and a store that answers nothing.
// It is test equipment: no node code imports it.
package fakes3

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/remotepages/sigv4"
)

type object struct {
	data []byte
	etag string
}

// Faults are what the server does wrong; the zero value is a healthy store.
type Faults struct {
	Latency  time.Duration // added before every answer
	Fail5xx  int           // answer 503 to every Nth request (1: all)
	Drop     int           // drop the connection of every Nth request (1: all)
	Down     bool          // drop every connection (the store is unreachable)
	OnlyPuts bool          // the faults apply to PUT and DELETE only
	OnlyGets bool          // the faults apply to GET and HEAD only
}

// Server is one fake store.
type Server struct {
	Bucket, AccessKey, Secret, Region string

	mu      sync.Mutex
	objects map[string]object
	faults  Faults
	n       atomic.Int64

	ln  net.Listener
	srv *http.Server

	// Counters, by method.
	Puts, PutBytes, Gets, GetBytes, Heads, Deletes, Lists, BadSignatures, Faulted atomic.Int64
}

// Start listens on 127.0.0.1 (a free port) and serves until Close.
func Start(bucket, accessKey, secret, region string) (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{Bucket: bucket, AccessKey: accessKey, Secret: secret, Region: region, objects: map[string]object{}, ln: ln}
	s.srv = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	return s, nil
}

// URL is the endpoint to configure (http://127.0.0.1:<port>).
func (s *Server) URL() string { return "http://" + s.ln.Addr().String() }

// Close stops the server.
func (s *Server) Close() { _ = s.srv.Close() }

// Requests is the number of requests the server received.
func (s *Server) Requests() int64 { return s.n.Load() }

// SetFaults replaces the active faults.
func (s *Server) SetFaults(f Faults) {
	s.mu.Lock()
	s.faults = f
	s.mu.Unlock()
}

// Keys lists the stored keys under prefix, sorted.
func (s *Server) Keys(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Object returns a stored object's bytes.
func (s *Server) Object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[key]
	return o.data, ok
}

// Bytes is the total stored under prefix.
func (s *Server) Bytes(prefix string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, o := range s.objects {
		if strings.HasPrefix(k, prefix) {
			n += int64(len(o.data))
		}
	}
	return n
}

func (s *Server) fault(method string) (Faults, bool) {
	s.mu.Lock()
	f := s.faults
	s.mu.Unlock()
	put := method == http.MethodPut || method == http.MethodDelete
	if (f.OnlyPuts && !put) || (f.OnlyGets && put) {
		return Faults{}, false
	}
	return f, true
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := s.n.Add(1)
	if f, on := s.fault(r.Method); on {
		if f.Latency > 0 {
			time.Sleep(f.Latency)
		}
		if f.Down || (f.Drop > 0 && n%int64(f.Drop) == 0) {
			s.Faulted.Add(1)
			drop(w)
			return
		}
		if f.Fail5xx > 0 && n%int64(f.Fail5xx) == 0 {
			s.Faulted.Add(1)
			http.Error(w, "<Error><Code>ServiceUnavailable</Code></Error>", http.StatusServiceUnavailable)
			return
		}
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	if !s.verify(r, body) {
		s.BadSignatures.Add(1)
		http.Error(w, "<Error><Code>SignatureDoesNotMatch</Code></Error>", http.StatusForbidden)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")
	if bucket != s.Bucket {
		http.Error(w, "<Error><Code>NoSuchBucket</Code></Error>", http.StatusNotFound)
		return
	}
	switch {
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2":
		s.list(w, r)
	case r.Method == http.MethodPut && key != "":
		s.put(w, r, key, body)
	case (r.Method == http.MethodGet || r.Method == http.MethodHead) && key != "":
		s.get(w, r, key)
	case r.Method == http.MethodDelete && key != "":
		s.mu.Lock()
		delete(s.objects, key)
		s.mu.Unlock()
		s.Deletes.Add(1)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unsupported", http.StatusNotImplemented)
	}
}

func drop(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, _, err := hj.Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

// verify checks the request's SigV4 Authorization header and payload hash.
func (s *Server) verify(r *http.Request, body []byte) bool {
	auth := r.Header.Get("Authorization")
	const algo = "AWS4-HMAC-SHA256 "
	if !strings.HasPrefix(auth, algo) {
		return false
	}
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(auth, algo), ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[k] = v
	}
	cred := strings.SplitN(fields["Credential"], "/", 2)
	if len(cred) != 2 || cred[0] != s.AccessKey {
		return false
	}
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	if r.Header.Get("x-amz-content-sha256") != payload {
		return false
	}
	now, err := time.Parse("20060102T150405Z", r.Header.Get("x-amz-date"))
	if err != nil || time.Since(now).Abs() > 15*time.Minute {
		return false
	}
	signed := strings.Split(fields["SignedHeaders"], ";")
	uri := r.URL.EscapedPath()
	sig, scope := sigv4.Sign(r.Method, uri, r.URL.RawQuery, r.Host, r.Header, signed, payload, s.Region, s.Secret, now)
	return cred[1] == scope && sig == fields["Signature"]
}

func (s *Server) put(w http.ResponseWriter, r *http.Request, key string, body []byte) {
	s.mu.Lock()
	cur, exists := s.objects[key]
	if m := r.Header.Get("If-None-Match"); m == "*" && exists {
		s.mu.Unlock()
		http.Error(w, "<Error><Code>PreconditionFailed</Code></Error>", http.StatusPreconditionFailed)
		return
	}
	if m := r.Header.Get("If-Match"); m != "" && (!exists || cur.etag != m) {
		s.mu.Unlock()
		http.Error(w, "<Error><Code>PreconditionFailed</Code></Error>", http.StatusPreconditionFailed)
		return
	}
	sum := md5.Sum(body)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	s.objects[key] = object{data: append([]byte(nil), body...), etag: etag}
	s.mu.Unlock()
	s.Puts.Add(1)
	s.PutBytes.Add(int64(len(body)))
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func (s *Server) get(w http.ResponseWriter, r *http.Request, key string) {
	s.mu.Lock()
	o, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
		return
	}
	data := o.data
	status := http.StatusOK
	if rg := r.Header.Get("Range"); rg != "" {
		var a, b int64
		if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &a, &b); err != nil || a < 0 || b < a || a >= int64(len(data)) {
			http.Error(w, "<Error><Code>InvalidRange</Code></Error>", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if b >= int64(len(data)) {
			b = int64(len(data)) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(data)))
		data = data[a : b+1]
		status = http.StatusPartialContent
	}
	w.Header().Set("ETag", o.etag)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		s.Heads.Add(1)
		return
	}
	s.Gets.Add(1)
	s.GetBytes.Add(int64(len(data)))
	_, _ = w.Write(data)
}

type listContents struct {
	Key  string `xml:"Key"`
	Size int64  `xml:"Size"`
	ETag string `xml:"ETag"`
}

type listResult struct {
	XMLName               xml.Name       `xml:"ListBucketResult"`
	Contents              []listContents `xml:"Contents"`
	IsTruncated           bool           `xml:"IsTruncated"`
	NextContinuationToken string         `xml:"NextContinuationToken,omitempty"`
}

// list pages 1000 keys at a time; the continuation token is the last key.
func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	prefix, after := r.URL.Query().Get("prefix"), r.URL.Query().Get("continuation-token")
	keys := s.Keys(prefix)
	var res listResult
	s.mu.Lock()
	for _, k := range keys {
		if after != "" && k <= after {
			continue
		}
		if len(res.Contents) == 1000 {
			res.IsTruncated = true
			res.NextContinuationToken = res.Contents[len(res.Contents)-1].Key
			break
		}
		o := s.objects[k]
		res.Contents = append(res.Contents, listContents{Key: k, Size: int64(len(o.data)), ETag: o.etag})
	}
	s.mu.Unlock()
	s.Lists.Add(1)
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(res)
}
