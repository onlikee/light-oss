package handler

import (
	"errors"
	"net/http"
	"time"
)

const archiveWriteTimeout = time.Minute

// Arm the socket only while writing ZIP bytes. Compressing the next member or
// a large download making steady progress doesn't consume a transfer deadline.
type archiveResponseWriter struct {
	http.ResponseWriter
}

func (w archiveResponseWriter) Write(data []byte) (int, error) {
	controller := http.NewResponseController(w.ResponseWriter)
	err := controller.SetWriteDeadline(time.Now().Add(archiveWriteTimeout))
	if errors.Is(err, http.ErrNotSupported) {
		// In-memory writers and some third-party adapters have no socket control.
		return w.ResponseWriter.Write(data)
	}
	if err != nil {
		return 0, err
	}
	n, writeErr := w.ResponseWriter.Write(data)
	return n, errors.Join(writeErr, controller.SetWriteDeadline(time.Time{}))
}
