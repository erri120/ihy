// Offline export API handlers. Thin over export.Service: auth, body
// decode, error mapping, response shaping.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"ihy/internal/api/gen"
	"ihy/internal/auth"
	"ihy/internal/export"
	"ihy/internal/stream"
)

func (s *Server) ListOfflineExports(w http.ResponseWriter, r *http.Request) {
	user, ok := s.exportUser(w, r)
	if !ok {
		return
	}
	details, err := s.export.List(r.Context(), user.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := []gen.OfflineExport{}
	for _, d := range details {
		out = append(out, genOfflineExport(d))
	}
	writeOK(w, out)
}

func (s *Server) CreateOfflineExport(w http.ResponseWriter, r *http.Request) {
	user, ok := s.exportUser(w, r)
	if !ok {
		return
	}
	var in gen.OfflineExportInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	id, err := s.export.Create(r.Context(), user.ID,
		deref(in.Name), in.ScopeType, derefScopeMBID(in.ScopeMbid), in.ProfileName)
	if err != nil {
		writeExportErr(w, err)
		return
	}
	detail, err := s.export.Get(r.Context(), user.ID, false, id)
	if err != nil {
		writeExportErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(genOfflineExport(detail))
}

func (s *Server) GetOfflineExport(w http.ResponseWriter, r *http.Request, id int64) {
	user, ok := s.exportUser(w, r)
	if !ok {
		return
	}
	// Reading is owner-only for everyone, admins included.
	detail, err := s.export.Get(r.Context(), user.ID, false, id)
	if err != nil {
		writeExportErr(w, err)
		return
	}
	writeOK(w, genOfflineExport(detail))
}

func (s *Server) UpdateOfflineExport(w http.ResponseWriter, r *http.Request, id int64) {
	user, ok := s.exportUser(w, r)
	if !ok {
		return
	}
	var in gen.OfflineExportInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	detail, err := s.export.Patch(r.Context(), user.ID, false, id, export.Input{
		Name:        in.Name,
		ScopeType:   &in.ScopeType,
		ScopeMBID:   scopeMBIDStr(in.ScopeMbid),
		ProfileName: &in.ProfileName,
	})
	if err != nil {
		writeExportErr(w, err)
		return
	}
	writeOK(w, genOfflineExport(detail))
}

func (s *Server) DeleteOfflineExport(w http.ResponseWriter, r *http.Request, id int64) {
	user, ok := s.exportUser(w, r)
	if !ok {
		return
	}
	// Admins may delete any export; regular users only their own.
	if err := s.export.Delete(r.Context(), user.ID, user.IsAdmin, id); err != nil {
		writeExportErr(w, err)
		return
	}
	writeOK(w, gen.Status{Status: "deleted"})
}

func (s *Server) GetOfflineExportManifest(w http.ResponseWriter, r *http.Request, id int64) {
	user, ok := s.exportUser(w, r)
	if !ok {
		return
	}
	entries, etag, err := s.export.Manifest(r.Context(), user.ID, false, id)
	if err != nil {
		writeExportErr(w, err)
		return
	}
	w.Header().Set("ETag", `"`+etag+`"`)
	out := []gen.ManifestEntry{}
	for _, e := range entries {
		out = append(out, genManifestEntry(e))
	}
	writeOK(w, out)
}

func (s *Server) DownloadOfflineExportFile(w http.ResponseWriter, r *http.Request, id, fileId int64) {
	user, ok := s.exportUser(w, r)
	if !ok {
		return
	}
	f, st, sha, err := s.export.OpenFile(r.Context(), user.ID, false, id, fileId)
	if err != nil {
		writeExportErr(w, err)
		return
	}
	defer f.Close()
	// Content-Type from the export's profile container; ETag from the
	// manifest row's content hash.
	if profileName, perr := s.export.ProfileOf(r.Context(), id); perr == nil {
		if p, lerr := s.export.LoadProfile(r.Context(), profileName); lerr == nil {
			w.Header().Set("Content-Type", stream.ContentType(p.Container))
		}
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%s-%x"`, sha, st.Size()))
	http.ServeContent(w, r, "", st.ModTime(), f)
}

// --- helpers ---

func (s *Server) exportUser(w http.ResponseWriter, r *http.Request) (auth.User, bool) {
	if s.export == nil {
		writeErr(w, http.StatusServiceUnavailable, "exports unavailable")
		return auth.User{}, false
	}
	user, err := s.userFromCtx(r.Context())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return auth.User{}, false
	}
	return user, true
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefScopeMBID(u *openapi_types.UUID) string {
	if u == nil {
		return ""
	}
	return string(u.String())
}

func scopeMBIDStr(u *openapi_types.UUID) *string {
	if u == nil {
		return nil
	}
	s := u.String()
	return &s
}

// writeExportErr maps service sentinels to status codes.
func writeExportErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, export.ErrNotFound):
		writeErr(w, http.StatusNotFound, "unknown export")
	case errors.Is(err, export.ErrForbidden):
		writeErr(w, http.StatusForbidden, "not the export's owner")
	case errors.Is(err, export.ErrUnknownProfile):
		writeErr(w, http.StatusNotFound, "unknown profile")
	case errors.Is(err, export.ErrUnknownScope):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, export.ErrBadScope):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, export.ErrNotReady):
		writeErr(w, http.StatusNotFound, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

func genOfflineExport(d export.Detail) gen.OfflineExport {
	var mb *openapi_types.UUID
	if d.ScopeMBID != "" {
		u := uuidOf(d.ScopeMBID)
		mb = &u
	}
	return gen.OfflineExport{
		Id:             d.ID,
		UserId:         d.UserID,
		Name:           ptr(d.Name),
		ScopeType:      d.ScopeType,
		ScopeMbid:      mb,
		ProfileName:    d.ProfileName,
		Status:         d.Status,
		Error:          ptr(d.Error),
		DoneFiles:      d.DoneFiles,
		TotalFiles:     d.TotalFiles,
		LastDownloadAt: d.Downloaded,
		CreatedAt:      d.Created,
		UpdatedAt:      d.Updated,
	}
}

func genManifestEntry(e export.ManifestEntry) gen.ManifestEntry {
	out := gen.ManifestEntry{
		FileId:      e.FileID,
		Sha256:      e.SHA256,
		SizeBytes:   e.Size,
		SourceMtime: e.SourceMtime,
		DurationMs:  intPtr(e.DurationMS),
	}
	if e.Recording != "" {
		u := uuidOf(e.Recording)
		out.RecordingMbid = &u
	}
	if e.Release != "" {
		u := uuidOf(e.Release)
		out.ReleaseMbid = &u
	}
	return out
}
