// Package cloudfrontgate is a plugin for CloudFrontGate.
package cloudfrontgate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// CFAPI is the CloudFront API URL.
	CFAPI = "https://d7uri8nf7uskq.cloudfront.net/tools/list-cloudfront-ips"
	// HTTPTimeoutDefault is the default HTTP timeout in seconds.
	HTTPTimeoutDefault = 5

	minRefreshInterval  = time.Second
	initialRetryBackoff = time.Second
	maxRetryBackoff     = 5 * time.Minute
)

// cfAPIURL is the URL New fetches from. Tests point it at a local server.
var cfAPIURL = CFAPI //nolint:gochecknoglobals // overridden by tests only

// Config the plugin configuration.
type Config struct {
	// RefreshInterval is the interval between IP range updates
	RefreshInterval string `json:"refreshInterval,omitempty"`
	// AllowedIPs is a list of custom IP addresses or CIDR ranges that are allowed
	AllowedIPs []string `json:"allowedIPs,omitempty"`
}

// CreateConfig creates the default plugin configuration.
func CreateConfig() *Config {
	return &Config{
		RefreshInterval: "24h",
	}
}

// CloudFrontGate is a CloudFrontGate plugin.
type CloudFrontGate struct {
	next http.Handler

	name string
	ips  *ipstore

	allowedIPs []net.IPNet
}

// New creates a new CloudFrontGate plugin.
//
// New never makes a network call. Traefik calls New for every router that uses
// the middleware, on every pod and on every configuration rebuild, and drops the
// router when New returns an error. The CloudFront IP ranges therefore come from
// one process-wide store that starts from a built-in snapshot and refreshes in
// the background, so a slow or unreachable CloudFront API cannot remove routes.
func New(_ context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	refreshInterval, err := time.ParseDuration(config.RefreshInterval)
	if err != nil {
		return nil, fmt.Errorf("failed to parse refresh interval: %w", err)
	}
	if refreshInterval < minRefreshInterval {
		return nil, fmt.Errorf("refresh interval %s is shorter than the minimum of %s", refreshInterval, minRefreshInterval)
	}

	allowedIPs, err := parseCIDRs(config.AllowedIPs)
	if err != nil {
		return nil, fmt.Errorf("failed to parse trusted IPs: %w", err)
	}

	return &CloudFrontGate{
		next:       next,
		name:       name,
		ips:        sharedStore(cfAPIURL, refreshInterval), //nolint:contextcheck // the store outlives this configuration's context
		allowedIPs: allowedIPs,
	}, nil
}

func (cf *CloudFrontGate) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	remoteIP := net.ParseIP(strings.Split(req.RemoteAddr, ":")[0])
	if remoteIP == nil || !(containsIP(cf.allowedIPs, remoteIP) || cf.ips.Contains(remoteIP)) {
		http.Error(rw, "Forbidden", http.StatusForbidden)
		return
	}

	cf.next.ServeHTTP(rw, req)
}

// Traefik calls New once per router, so one IP list and refresh loop per
// process can only be shared through package state.
var (
	storesMu sync.Mutex              //nolint:gochecknoglobals // see above
	stores   = map[string]*ipstore{} //nolint:gochecknoglobals // see above
)

// sharedStore returns the process-wide store for apiURL, creating it and
// starting its refresh loop on first use. The loop is deliberately not tied to
// the context Traefik passes to New: that context belongs to one configuration,
// and the store outlives configuration rebuilds.
func sharedStore(apiURL string, refreshInterval time.Duration) *ipstore {
	storesMu.Lock()
	defer storesMu.Unlock()

	if ips, ok := stores[apiURL]; ok {
		ips.lowerRefreshInterval(refreshInterval)
		return ips
	}

	ips := newIPStore(apiURL, refreshInterval)
	stores[apiURL] = ips
	go ips.run(context.Background())
	return ips
}

type ipstore struct {
	cfAPI      string
	timeout    time.Duration
	minBackoff time.Duration
	maxBackoff time.Duration

	mu              sync.Mutex
	refreshInterval time.Duration
	// wake tells run that the interval was shortened, so it does not sit out
	// a wait computed from the old, longer interval.
	wake chan struct{}

	atomic.Value // []net.IPNet
}

// newIPStore returns a store holding the built-in CloudFront snapshot.
func newIPStore(cfURL string, refreshInterval time.Duration) *ipstore {
	ips := &ipstore{
		cfAPI:           cfURL,
		timeout:         HTTPTimeoutDefault * time.Second,
		minBackoff:      initialRetryBackoff,
		maxBackoff:      maxRetryBackoff,
		refreshInterval: refreshInterval,
		wake:            make(chan struct{}, 1),
	}

	fallback, err := parseCIDRs(fallbackCIDRs)
	if err != nil {
		// Covered by tests; never expected at runtime.
		log.Printf("cloudfrontgate: invalid built-in CloudFront IP ranges: %v", err)
		fallback = []net.IPNet{}
	}
	ips.Store(fallback)
	return ips
}

func (ips *ipstore) interval() time.Duration {
	ips.mu.Lock()
	defer ips.mu.Unlock()
	return ips.refreshInterval
}

// lowerRefreshInterval makes the store honor the shortest interval any
// middleware instance has asked for since the process started. It wakes the
// refresh loop so the new interval applies at once. The interval never rises
// again: Traefik does not tell a plugin when a middleware instance is removed.
func (ips *ipstore) lowerRefreshInterval(d time.Duration) {
	ips.mu.Lock()
	defer ips.mu.Unlock()
	if d >= ips.refreshInterval {
		return
	}
	ips.refreshInterval = d
	select {
	case ips.wake <- struct{}{}:
	default: // a wake-up is already pending
	}
}

// run updates the store immediately and then every refresh interval. After a
// failed update it keeps the current list and retries with exponential backoff,
// capped at the refresh interval.
func (ips *ipstore) run(ctx context.Context) {
	backoff := ips.minBackoff
	for {
		wait := ips.interval()
		if err := ips.Update(ctx); err != nil {
			if backoff < wait {
				wait = backoff
			}
			log.Printf("cloudfrontgate: failed to update CloudFront IP ranges, keeping the current list and retrying in %s: %v", wait, err)
			backoff *= 2
			if backoff > ips.maxBackoff {
				backoff = ips.maxBackoff
			}
		} else {
			backoff = ips.minBackoff
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-ips.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (ips *ipstore) Contains(ip net.IP) bool {
	cidrs, ok := ips.Load().([]net.IPNet)
	if !ok {
		return false
	}
	return containsIP(cidrs, ip)
}

// Update fetches the latest CloudFront IP ranges and replaces the stored list.
// On any error, including an empty result, the stored list is left unchanged.
func (ips *ipstore) Update(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, ips.timeout)
	defer cancel()

	cidrs, err := ips.fetch(ctx)
	if err != nil {
		return err
	}
	if len(cidrs) == 0 {
		return errors.New("CloudFront API returned no IP ranges")
	}

	ips.Store(cidrs)
	return nil
}

func (ips *ipstore) fetch(ctx context.Context) ([]net.IPNet, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ips.cfAPI, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	client := http.Client{Timeout: ips.timeout}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute request: %w", err)
	}
	defer func() {
		if closeErr := res.Body.Close(); closeErr != nil {
			log.Printf("cloudfrontgate: failed to close response body: %v", closeErr)
		}
	}()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected response status: %s", res.Status)
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	resp := CFResponse{}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	return parseResponse(resp)
}

// CFResponse is a CloudFront API response.
type CFResponse struct {
	/*
		{
			"CLOUDFRONT_GLOBAL_IP_LIST": ["120.52.22.96/27", "205.251.249.0/24", "180.163.57.128/26", "204.246.168.0/22", "111.13.171.128/26", ... ],
			"CLOUDFRONT_REGIONAL_EDGE_IP_LIST": ["13.113.196.64/26", "13.113.203.0/24", "52.199.127.192/26", "13.124.199.0/24", "3.35.130.128/25", "..."]
		}
	*/
	GlobalIPList       []string `json:"CLOUDFRONT_GLOBAL_IP_LIST"`        //nolint:tagliatelle
	RegionalEdgeIPList []string `json:"CLOUDFRONT_REGIONAL_EDGE_IP_LIST"` //nolint:tagliatelle
}

// parseResponse requires both lists. A response missing one of them would
// otherwise replace the stored list and reject that list's ranges until the
// next successful refresh.
func parseResponse(resp CFResponse) ([]net.IPNet, error) {
	if len(resp.GlobalIPList) == 0 || len(resp.RegionalEdgeIPList) == 0 {
		return nil, fmt.Errorf("incomplete CloudFront API response: %d global and %d regional edge ranges",
			len(resp.GlobalIPList), len(resp.RegionalEdgeIPList))
	}
	globalIPList, err := parseCIDRs(resp.GlobalIPList)
	if err != nil {
		return nil, fmt.Errorf("failed to parse CLOUDFRONT_GLOBAL_IP_LIST CIDRs: %w", err)
	}
	regionalEdgeIPList, err := parseCIDRs(resp.RegionalEdgeIPList)
	if err != nil {
		return nil, fmt.Errorf("failed to parse CLOUDFRONT_REGIONAL_EDGE_IP_LIST CIDRs: %w", err)
	}
	return append(globalIPList, regionalEdgeIPList...), nil
}

func containsIP(cidrs []net.IPNet, ip net.IP) bool {
	for _, ipNet := range cidrs {
		if ipNet.Contains(ip) {
			return true
		}
	}
	return false
}

func parseCIDRs(ips []string) ([]net.IPNet, error) {
	trustedIPs := make([]net.IPNet, 0, len(ips))
	for _, ip := range ips {
		if !strings.Contains(ip, "/") {
			ip += "/32"
		}
		_, ipNet, err := net.ParseCIDR(ip)
		if err != nil {
			return nil, fmt.Errorf("failed to parse CIDR: %w", err)
		}
		trustedIPs = append(trustedIPs, *ipNet)
	}
	return trustedIPs, nil
}
