package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// answer is the reply to an API request: a value, sent as JSON, or an error.
// Neither means that it has written the reply itself.
type answer func(w http.ResponseWriter, r *http.Request) (any, error)

// refusal is an error that lies in the request or in the state it comes at,
// not in the service.
type refusal struct {
	status int
	reason string
	detail map[string]any // sent with the reason
}

func (r refusal) Error() string { return r.reason }

func badRequest(format string, args ...any) error {
	return refusal{status: http.StatusBadRequest, reason: fmt.Errorf(format, args...).Error()}
}

// unknown answers a path the API does not have.
func unknown(w http.ResponseWriter, _ *http.Request) {
	refuse(w, http.StatusNotFound, http.StatusText(http.StatusNotFound))
}

// refuse sends an error with nothing but its reason.
func refuse(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, map[string]any{"error": reason})
}

// on serves an answer for one method.
func on(method string, answer answer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			refuse(w, http.StatusMethodNotAllowed, http.StatusText(http.StatusMethodNotAllowed))
			return
		}
		value, err := answer(w, r)
		var refused refusal
		switch {
		case errors.As(err, &refused):
			body := map[string]any{"error": err.Error()}
			maps.Copy(body, refused.detail)
			writeJSON(w, refused.status, body)
		case err != nil:
			refuse(w, http.StatusInternalServerError, err.Error())
		case value != nil:
			writeJSON(w, http.StatusOK, value)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}

// readBody reads the one JSON object of a request into out, which names every
// field it may have.
func readBody(w http.ResponseWriter, r *http.Request, out any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return badRequest("無效請求內容: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return badRequest("無效請求內容: 只能提交一個 JSON 物件")
	}
	return nil
}

// allowLongResponse lifts the time limit on an answer that takes as long as
// the data it goes through.
func allowLongResponse(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
}

// number is a query value from 1 to most, or the fallback without a usable one.
func number(query url.Values, name string, fallback, most int) int {
	n, err := strconv.Atoi(query.Get(name))
	if err != nil || n <= 0 {
		return fallback
	}
	return min(n, most)
}
