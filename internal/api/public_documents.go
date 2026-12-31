package api

import (
	"log/slog"
	"net/http"
	"strconv"
	"sync"

	"github.com/cyoda/cyoda-go/internal/common"
)

// documents holds the public documents that do not change while the process runs,
// each built when it is first asked for. The requests for one share its bytes:
// anyone can ask, hundreds of times on one connection, and leave the answers
// unread.
type documents struct {
	mu    sync.Mutex
	built map[string][]byte
}

// serve answers with the document of name, which build makes.
func (d *documents) serve(w http.ResponseWriter, r *http.Request, name, contentType string, build func() ([]byte, error)) {
	body, ok := d.load(w, r, name, build)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if _, err := w.Write(body); err != nil {
		slog.Debug("client left a public document unread", "pkg", "api", "document", name, "err", err)
	}
}

// load returns the document of name, which build makes. A failure of build is
// answered with 500 and not kept.
func (d *documents) load(w http.ResponseWriter, r *http.Request, name string, build func() ([]byte, error)) ([]byte, bool) {
	body, err := d.get(name, build)
	if err != nil {
		common.WriteError(w, r, common.Internal("failed to build a public document", err))
		return nil, false
	}
	return body, true
}

func (d *documents) get(name string, build func() ([]byte, error)) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if body, ok := d.built[name]; ok {
		return body, nil
	}
	body, err := build()
	if err != nil {
		return nil, err
	}
	if d.built == nil {
		d.built = make(map[string][]byte)
	}
	d.built[name] = body
	return body, nil
}
