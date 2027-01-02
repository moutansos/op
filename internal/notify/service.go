package notify

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

type Options struct {
	Debounce          time.Duration
	IgnoreDirectories []string
	OpenCode2         OpenCode2Config
	Providers         []ProviderConfig
	HTTPClient        *http.Client
	// Link delivers to muxplane over the outgoing connection. Nil has none.
	Link   *Link
	Logger *slog.Logger
}

type Service struct {
	Notifier *Notifier
	Ingest   *Ingest
	monitor  *Monitor
	logger   *slog.Logger
}

func New(options Options) (*Service, error) {
	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}
	providers, err := NewProviders(options.Providers, options.HTTPClient)
	if err != nil {
		return nil, err
	}
	if options.Link != nil {
		providers = withLink(options.Link, options.Providers, providers)
	}
	notifier := NewNotifier(providers, options.IgnoreDirectories, logger)
	service := &Service{
		Notifier: notifier,
		Ingest:   NewIngest(notifier, logger),
		logger:   logger,
	}
	if options.OpenCode2.Enabled {
		client := newOpenCode2Client(options.OpenCode2, logger)
		service.monitor = newMonitor(client, notifier, options.OpenCode2.DesktopBaseURL, options.Debounce, logger)
		service.monitor.serverURL = client.publicServerURL()
	}
	return service, nil
}

func (s *Service) WatchOpenCode2(ctx context.Context) error {
	if s == nil || s.monitor == nil {
		return nil
	}
	return s.monitor.Run(ctx)
}
