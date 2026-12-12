package app

import "gopkg.d7z.net/gitea-pages/internal/script"

type siteStatus struct {
	State   string `json:"state"`
	Desired string `json:"desired"`
	Actual  string `json:"actual"`
	Failure string `json:"failure"`
	Default bool   `json:"default"`
	Custom  bool   `json:"custom"`
	Pending bool   `json:"pending"`
}

// siteStatusLocked describes the published routes and the last attempt for the
// current target. A pending acknowledgement alone never means an update is due.
func (a *App) siteStatusLocked(id int64) siteStatus {
	site := a.sites[id]
	s := siteStatus{State: "unavailable"}
	release := a.active[id]
	available := release != nil && a.readyLocked()
	updating := false
	if a.preview {
		s.Default = available
		if a.previewFailed {
			s.Failure = "preview_reload_failed"
		}
	} else {
		s.Desired = site.TarGzSHA256
		record := a.records[id]
		updating = record.Applied != a.publicationTarget(site)
		if !updating {
			s.Failure = string(record.Failure)
			if record.Pending != nil {
				_, eligible := a.publicationSiteLocked(id)
				s.Pending = eligible && a.canReportLocked(record)
			}
		}
		if available {
			published := a.routes.Load().byRepo[id].published
			s.Default, s.Custom = published.standard, published.custom
		}
	}
	if !s.Default && !s.Custom {
		return s
	}
	s.Actual = release.version.Site.TarGzSHA256
	switch {
	case updating:
		s.State = "updating"
	case s.Failure != "" || !s.Default || site.CustomDomain != nil && !s.Custom:
		s.State = "degraded"
	default:
		s.State = "ready"
	}
	return s
}

func (a *App) scriptStatus(id int64, caller *activeRelease) script.SiteStatus {
	a.mu.RLock()
	defer a.mu.RUnlock()
	status := a.siteStatusLocked(id)
	return script.SiteStatus{
		State:              status.State,
		Version:            status.Actual,
		DesiredVersion:     status.Desired,
		Failure:            status.Failure,
		Default:            status.Default,
		Custom:             status.Custom,
		Current:            status.Actual != "" && caller == a.active[id],
		LastSuccessfulSync: a.syncState.Checked,
	}
}
