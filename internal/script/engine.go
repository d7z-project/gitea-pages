// Package script owns runtime-independent host capabilities and service scheduling.
package script

import (
	"context"
	"net/http"
	"time"

	"github.com/spf13/afero"
	"gopkg.d7z.net/middleware/storage"
	"gopkg.d7z.net/middleware/subscribe"
)

// Engine validates with a restricted host. Start creates a fresh instance
// whose lifetime is independent of the startup deadline.
type Engine interface {
	Validate(context.Context, Host, string) (Plan, error)
	Start(context.Context, Host, string) (Instance, error)
}

type Plan struct{ ActivateOnPublish bool }

// Instance receives Activate before any calls to Serve. Drain stops
// background work while connected clients finish. Close cancels all work
// and Wait joins it.
type Instance interface {
	Serve(*Writer, *http.Request)
	Activate()
	Drain()
	Close()
	Wait()
}

type SiteStatus struct {
	State, Version, DesiredVersion, Failure string
	Current, Default, Custom                bool
	LastSuccessfulSync                      time.Time
}

type Host struct {
	Owner, Repo, Version, RepoID, ServiceName, Runtime string
	Preview                                            bool
	Status                                             func() SiteStatus
	Files                                              afero.Fs
	Storage                                            storage.Storage
	RepoDB, OrgDB                                      Database
	Event, VersionEvent                                subscribe.Subscriber
	MaxBody                                            int64
	AtomicFileReplace                                  bool
	Fetch                                              FetchConfig
	Proxy                                              func(*Writer, *http.Request, string, http.Header)
	Diagnostic                                         func(context.Context, string, string)
	Resources                                          *Resources
	// Background is canceled before a replacement may activate. The engine
	// calls BackgroundDone after the last callback capable of scheduling work.
	Background     context.Context
	BackgroundDone func()
	OnFailure      func()
}
