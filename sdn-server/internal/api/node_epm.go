package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
)

const maxNodeEPMBytes = 6 << 20

// NodeEPMService is the node identity wire lane. *epm.Service satisfies it.
type NodeEPMService interface {
	GetNodeEPM() []byte
	GetNodeEPMCID() (string, error)
	OpenNodeEPM() ([]byte, epm.Sharing)
	UpdateProfileFromEPM([]byte, *epm.Sharing) error
}

// NodeEPMCommit stores, pins, and publishes the publisher-signed record after
// the service has rebuilt it. The executable supplies the node-specific lane.
type NodeEPMCommit func(context.Context, []byte) error

// NewNodeEPMHandler serves the raw $EPM contract for GET/PUT /api/node/epm.
// JSON is a derived read projection on the separate /api/node/epm/json route
// and is never accepted here.
//
// GET is the record as everyone gets it, its details encrypted unless their
// owner chose otherwise. GET ?open=true, for the admin, is the record in the
// clear.
//
// PUT takes a record in the clear. ?readers=<peer ID>,<peer ID> encrypts its
// details for those peers and this node, ?unencrypted=true sends them in the
// clear, and without either whoever could read them still can. It answers like
// GET ?open=true.
//
// readerKey finds the encryption key of a reader.
func NewNodeEPMHandler(service NodeEPMService, readerKey func(string) ([]byte, error), commit NodeEPMCommit) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			nodeEPMError(w, http.StatusServiceUnavailable, "epm_unavailable", "The node identity is unavailable.")
			return
		}
		switch r.Method {
		case http.MethodGet:
			writeNodeEPM(w, service, r.URL.Query().Has("open"))
		case http.MethodPut:
			storeNodeEPM(w, r, service, readerKey, commit)
		default:
			w.Header().Set("Allow", "GET, PUT")
			nodeEPMError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use GET or PUT.")
		}
	})
}

func storeNodeEPM(w http.ResponseWriter, r *http.Request, service NodeEPMService, readerKey func(string) ([]byte, error), commit NodeEPMCommit) {
	if commit == nil {
		nodeEPMError(w, http.StatusNotImplemented, "epm_store_unavailable", "This node cannot store and publish its identity.")
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != epm.EPMContentType {
		nodeEPMError(w, http.StatusUnsupportedMediaType, "flatbuffer_required", "JSON profiles are not accepted. Send a size-prefixed EPM FlatBuffer.")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxNodeEPMBytes+1))
	if err != nil {
		nodeEPMError(w, http.StatusBadRequest, "invalid_request", "The EPM record could not be read.")
		return
	}
	if len(body) > maxNodeEPMBytes {
		nodeEPMError(w, http.StatusRequestEntityTooLarge, "epm_too_large", fmt.Sprintf("The EPM record must be %d bytes or smaller.", maxNodeEPMBytes))
		return
	}
	sharing, err := epm.SharingFromQuery(r.URL.Query(), readerKey)
	if err != nil {
		nodeEPMError(w, http.StatusBadRequest, "invalid_readers", err.Error())
		return
	}
	if err := service.UpdateProfileFromEPM(body, sharing); err != nil {
		status := http.StatusInternalServerError
		code := "server_error"
		if errors.Is(err, epm.ErrInvalidProfileEPM) || epm.IsKeyPathValidationError(err) {
			status = http.StatusBadRequest
			code = "invalid_epm"
		} else if errors.Is(err, epm.ErrCannotEncryptProfile) || errors.Is(err, epm.ErrCannotSignProfile) {
			status = http.StatusConflict
			code = "cannot_encrypt"
		}
		nodeEPMError(w, status, code, err.Error())
		return
	}
	stored := service.GetNodeEPM()
	if len(stored) == 0 {
		nodeEPMError(w, http.StatusInternalServerError, "server_error", "The signed node identity is unavailable.")
		return
	}
	if err := commit(r.Context(), stored); err != nil {
		nodeEPMError(w, http.StatusBadGateway, "store_failed", "The node could not store and publish its identity.")
		return
	}
	writeNodeEPM(w, service, true)
}

func writeNodeEPM(w http.ResponseWriter, service NodeEPMService, open bool) {
	data := service.GetNodeEPM()
	if open {
		data, _ = service.OpenNodeEPM()
		w.Header().Set("Cache-Control", "no-store")
	}
	if len(data) == 0 {
		nodeEPMError(w, http.StatusNotFound, "not_found", "No node identity is available.")
		return
	}
	if cid, err := service.GetNodeEPMCID(); err == nil && cid != "" {
		w.Header().Set("X-SDN-EPM-CID", cid)
	}
	w.Header().Set("Content-Type", epm.EPMContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func nodeEPMError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"code": code, "message": message})
}

// NewNodeEPMReadersHandler answers who can read the details of the node's EPM:
// everyone when they are not encrypted, else the node and these peers.
func NewNodeEPMReadersHandler(service NodeEPMService) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			nodeEPMError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use GET.")
			return
		}
		if service == nil {
			nodeEPMError(w, http.StatusServiceUnavailable, "epm_unavailable", "The node identity is unavailable.")
			return
		}
		_, sharing := service.OpenNodeEPM()
		readers := make([]string, len(sharing.Readers))
		for i, reader := range sharing.Readers {
			readers[i] = reader.ID
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"encrypted": !sharing.Clear, "readers": readers})
	})
}
