package main

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/spacedatanetwork/sdn-server/plugins"
)

// handleModuleRuntimeConfig serves the generic admin control-plane route
// GET/PUT/PATCH /api/v1/modules/runtime/{moduleID}/config for runtime modules
// (such as timer-served flow services) that implement
// plugins.RuntimeConfigReconciler.
func handleModuleRuntimeConfig(w http.ResponseWriter, r *http.Request, mgr *plugins.Manager, moduleID string) {
	switch r.Method {
	case http.MethodGet:
		cfg, err := mgr.RuntimeModuleConfig(moduleID)
		if err != nil {
			status := http.StatusBadRequest
			if strings.Contains(err.Error(), "not found") {
				status = http.StatusNotFound
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-cache")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"moduleId": moduleID,
			"config":   cfg,
		})
	case http.MethodPut, http.MethodPatch:
		var payload struct {
			Config map[string]interface{} `json:"config"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid runtime config payload", http.StatusBadRequest)
			return
		}
		if payload.Config == nil {
			payload.Config = map[string]interface{}{}
		}
		applied, err := mgr.ApplyRuntimeModuleConfig(r.Context(), moduleID, payload.Config)
		if err != nil {
			status := http.StatusBadRequest
			if strings.Contains(err.Error(), "not found") {
				status = http.StatusNotFound
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-cache")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"moduleId": moduleID,
			"applied":  true,
			"config":   applied,
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
