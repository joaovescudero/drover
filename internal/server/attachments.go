package server

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/protocol"
)

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func attachmentName(name, mime string) string {
	name = filepath.Base(strings.TrimSpace(name))
	name = strings.Trim(unsafeName.ReplaceAllString(name, "-"), "-.")
	name = name[:min(len(name), 80)]
	ext := attachments.Ext(mime)
	if name == "" {
		return "image." + ext
	}
	if e := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), ".")); e != ext && !(ext == "jpg" && e == "jpeg") {
		name += "." + ext
	}
	return name
}

func (s *Server) hUploadAttachment(w http.ResponseWriter, r *http.Request) {
	project := r.URL.Query().Get("project")
	if _, ok := s.bundle(project); !ok {
		httpErr(w, 400, "unknown project")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, attachments.MaxSize))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			httpErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("image larger than %d MB", attachments.MaxSize>>20))
			return
		}
		httpErr(w, 400, err.Error())
		return
	}
	mime := http.DetectContentType(data)
	if _, ok := attachments.Allowed[mime]; !ok || len(data) == 0 {
		httpErr(w, http.StatusUnsupportedMediaType, "unsupported type ("+mime+"); use "+strings.Join(slices.Sorted(maps.Values(attachments.Allowed)), ", "))
		return
	}
	a, err := s.store.CreateAttachment(project, attachmentName(r.URL.Query().Get("name"), mime), mime, data)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	a.Ref = attachments.Ref(a.Name, a.ID)
	writeJSON(w, a)
}

func (s *Server) serveAttachment(w http.ResponseWriter, a *protocol.Attachment, data []byte) {
	h := w.Header()
	h.Set("Content-Type", a.Mime)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", a.Name))
	h.Set("Content-Security-Policy", "default-src 'none'")
	h.Set("Cache-Control", "private, max-age=86400")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

func (s *Server) hGetAttachment(w http.ResponseWriter, r *http.Request) {
	a, data, err := s.store.GetAttachment(r.PathValue("id"))
	if err != nil {
		httpErr(w, 404, "attachment not found")
		return
	}
	s.serveAttachment(w, a, data)
}

func (s *Server) hWorkerAttachment(w http.ResponseWriter, r *http.Request) {
	a, data, err := s.store.GetAttachment(r.PathValue("id"))
	if err != nil {
		httpErr(w, 404, "attachment not found")
		return
	}
	if _, ok := s.assigned(workerID(r), a.Project); !ok {
		httpErr(w, 404, "attachment not found")
		return
	}
	s.serveAttachment(w, a, data)
}
