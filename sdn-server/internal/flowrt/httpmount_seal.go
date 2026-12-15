package flowrt

import (
	"crypto/sha256"
	"hash"
	"net/http"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/httpabi"
	"github.com/spacedatanetwork/sdn-server/internal/streamseal"
)

// frameStreamMediaType is the size-prefixed SDS frame stream a data_proxy
// answers its records with.
const frameStreamMediaType = "application/vnd.sdn.flatbuffers.stream"

// answerSeal is the node's signature on one data_proxy answer (stack #2414).
// The answer stream gains a final $SSG Stream Signature frame over every byte
// the flow answered, the request-target, and the time (internal/streamseal).
// The flow's bytes pass through untouched. The host appends one frame and
// drops Content-Length, because the trailer lengthens the body.
//
// Only a body-carrying answer labelled as the frame stream is sealed. A 304,
// a HEAD and any other media type pass as they are. So does an answer whose
// exchange broke, which then goes unsigned and the client refuses it.
type answerSeal struct {
	signer *streamseal.Signer
	target string
	digest hash.Hash
	length uint64
	active bool
}

// newAnswerSeal returns the seal of one request on a data_proxy mount, or nil
// when the node signs nothing.
func newAnswerSeal(signer *streamseal.Signer, r *http.Request) *answerSeal {
	if signer == nil {
		return nil
	}
	// The request-target exactly as received: origin-form path and query.
	target := r.RequestURI
	if !strings.HasPrefix(target, "/") {
		target = r.URL.RequestURI()
	}
	return &answerSeal{signer: signer, target: target}
}

// begin decides, from the answer's status and headers, whether it is sealed.
// It returns the headers to stage, without Content-Length when it is.
func (s *answerSeal) begin(status int, method string, headers []httpabi.Header) []httpabi.Header {
	if s == nil {
		return headers
	}
	s.active = statusCarriesBody(status, method) && declaresFrameStream(headers) && streamseal.ValidTarget(s.target)
	if !s.active {
		return headers
	}
	s.digest = sha256.New()
	kept := make([]httpabi.Header, 0, len(headers))
	for _, h := range headers {
		if !strings.EqualFold(h.Name, "content-length") {
			kept = append(kept, h)
		}
	}
	return kept
}

// wrote covers bytes the answer has sent.
func (s *answerSeal) wrote(b []byte) {
	if s != nil && s.active {
		s.digest.Write(b)
		s.length += uint64(len(b))
	}
}

// trailer is the $SSG frame for everything sent, or nil when the answer is
// not sealed.
func (s *answerSeal) trailer() ([]byte, error) {
	if s == nil || !s.active {
		return nil, nil
	}
	var sum [sha256.Size]byte
	copy(sum[:], s.digest.Sum(nil))
	return s.signer.Trailer(s.target, s.length, sum, time.Now())
}

// declaresFrameStream reports whether the answer is labelled as the
// size-prefixed frame stream.
func declaresFrameStream(headers []httpabi.Header) bool {
	for _, h := range headers {
		if !strings.EqualFold(h.Name, "content-type") {
			continue
		}
		media := strings.ToLower(strings.TrimSpace(h.Value))
		if idx := strings.IndexByte(media, ';'); idx >= 0 {
			media = strings.TrimSpace(media[:idx])
		}
		if media == frameStreamMediaType {
			return true
		}
	}
	return false
}
