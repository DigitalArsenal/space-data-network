package main

import (
	"bytes"
	"io"
	"net/http"
	"time"
)

// followCostRequest is one admin request whose failure is measured, not fatal.
func followCostRequest(d *publicationDaemon, method, path, contentType string, body []byte) ([]byte, int, error) {
	req, err := http.NewRequest(method, d.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := (&http.Client{Timeout: 30 * time.Minute}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	return raw, res.StatusCode, err
}
