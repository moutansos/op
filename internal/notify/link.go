package notify

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Link is op's outgoing connection to muxplane.
type Link struct {
	// URL is muxplane's base URL. Webhook and parent providers aimed at the
	// same server are only used while the connection cannot deliver.
	URL string
	// NotifyPath is where muxplane accepts this machine's notifications.
	NotifyPath string
	Transport  http.RoundTripper
}

// Agent hooks give up after three seconds, and a dead connection takes longer
// than that to notice, so leave them time to see the fallback succeed.
const linkTimeout = 2 * time.Second

// A delivery outlives its hook, and op restart waits for it. Both attempts
// together must end well within the server's ten-second shutdown limit.
const fallbackTimeout = 5 * time.Second

type linkProvider struct {
	webhook  webhookProvider
	fallback []Provider
}

// withLink delivers over link, and moves the providers it replaces behind it
// so muxplane does not receive a notification twice.
func withLink(link *Link, configs []ProviderConfig, providers []Provider) []Provider {
	result := make([]Provider, 0, len(providers)+1)
	linked := &linkProvider{webhook: webhookProvider{
		client: &http.Client{Transport: link.Transport, Timeout: linkTimeout},
		url:    "http://muxplane" + link.NotifyPath,
		method: http.MethodPost,
	}}
	for i, provider := range providers {
		if kind := configs[i].Type; (kind == "webhook" || kind == "parent") && sameServer(configs[i].URL, link.URL) {
			linked.fallback = append(linked.fallback, provider)
			continue
		}
		result = append(result, provider)
	}
	return append(result, linked)
}

func sameServer(a, b string) bool {
	left, leftErr := url.Parse(a)
	right, rightErr := url.Parse(b)
	return leftErr == nil && rightErr == nil && left.Host != "" && origin(left) == origin(right)
}

func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[strings.ToLower(u.Scheme)]
	}
	return strings.ToLower(u.Scheme + "://" + u.Hostname() + ":" + port)
}

func (p *linkProvider) Type() string { return "muxplane" }

func (p *linkProvider) Send(ctx context.Context, notification Notification) error {
	// The link may deliver a notification and lose the answer. The ID lets
	// muxplane drop the fallback's copy.
	notification.ID = rand.Text()
	// Keep delivering if the hook that reported this hangs up.
	ctx = context.WithoutCancel(ctx)
	var failure error
	// Quota alerts come from muxplane, so they are not sent back to it unless
	// a provider asks for that.
	if notification.Type != TypeQuota {
		if failure = p.webhook.Send(ctx, notification); failure == nil {
			return nil
		}
		if len(p.fallback) == 0 {
			return failure
		}
	}
	ctx, cancel := context.WithTimeout(ctx, fallbackTimeout)
	defer cancel()
	var failures []error
	for _, provider := range p.fallback {
		if err := provider.Send(ctx, notification); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return errors.Join(append([]error{failure}, failures...)...)
}
