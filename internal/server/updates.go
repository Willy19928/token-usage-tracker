package server

import "net/http"

func (s *Server) updates(http.ResponseWriter, *http.Request) (any, error) {
	return s.Updates.Status(), nil
}

func (s *Server) checkUpdates(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.updated(s.Updates.Check(r.Context()))
}

func (s *Server) openUpdateDirectory(http.ResponseWriter, *http.Request) (any, error) {
	return s.updated(s.Updates.OpenDownloadDirectory())
}

func (s *Server) setUpdatePreferences(w http.ResponseWriter, r *http.Request) (any, error) {
	var body struct {
		AutoCheck   *bool   `json:"auto_check"`
		DownloadDir *string `json:"download_dir"`
	}
	if err := readBody(w, r, &body); err != nil {
		return nil, err
	}
	if body.AutoCheck == nil && body.DownloadDir == nil {
		return nil, badRequest("需要 auto_check 或 download_dir")
	}
	return s.updated(s.Updates.SetPreferences(body.AutoCheck, body.DownloadDir))
}

func (s *Server) installUpdate(w http.ResponseWriter, r *http.Request) (any, error) {
	var body struct {
		Confirm bool   `json:"confirm"`
		Version string `json:"version"`
	}
	if err := readBody(w, r, &body); err != nil {
		return nil, err
	}
	if !body.Confirm || body.Version == "" {
		return nil, badRequest("需要明確確認要更新的版本")
	}
	return s.updated(s.Updates.Install(body.Version))
}

// updated answers with the state an action left, or with why it was refused.
func (s *Server) updated(err error) (any, error) {
	if err != nil {
		return nil, refusal{status: http.StatusConflict, reason: err.Error()}
	}
	return s.Updates.Status(), nil
}
