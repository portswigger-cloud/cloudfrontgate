package cloudfrontgate

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

const validResponse = `{
	"CLOUDFRONT_GLOBAL_IP_LIST": ["120.52.22.96/27", "205.251.249.0/24", "180.163.57.128/26"],
	"CLOUDFRONT_REGIONAL_EDGE_IP_LIST": ["13.113.196.64/26", "13.113.203.0/24", "52.199.127.192/26"]
}`

// TestMain points New at a local server so no test reaches the real CloudFront API.
func TestMain(m *testing.M) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(validResponse))
	}))
	cfAPIURL = server.URL
	code := m.Run()
	server.Close()
	os.Exit(code)
}

func mustParseCIDRs(t *testing.T, cidrs []string) []net.IPNet {
	t.Helper()
	ipNets, err := parseCIDRs(cidrs)
	if err != nil {
		t.Fatalf("parseCIDRs() = %v", err)
	}
	return ipNets
}

func storedCIDRs(t *testing.T, ips *ipstore) []string {
	t.Helper()
	cidrs, ok := ips.Load().([]net.IPNet)
	if !ok {
		t.Fatalf("Failed to load CIDRs")
	}
	out := make([]string, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, c.String())
	}
	return out
}

func serve(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestFallbackCIDRsParse(t *testing.T) {
	ipNets, err := parseCIDRs(fallbackCIDRs)
	if err != nil {
		t.Fatalf("built-in CloudFront ranges do not parse: %v", err)
	}
	if len(ipNets) == 0 || len(ipNets) != len(fallbackCIDRs) {
		t.Fatalf("expected %d built-in ranges, got %d", len(fallbackCIDRs), len(ipNets))
	}
}

func TestNewIPStoreStartsFromFallback(t *testing.T) {
	ips := newIPStore("http://unused.invalid", time.Hour)
	if got := len(storedCIDRs(t, ips)); got != len(fallbackCIDRs) {
		t.Fatalf("expected %d fallback ranges, got %d", len(fallbackCIDRs), got)
	}
	// 13.32.0.0/15 is a CloudFront range in the snapshot.
	if !ips.Contains(net.ParseIP("13.32.1.1")) {
		t.Errorf("expected snapshot to contain 13.32.1.1")
	}
	if ips.Contains(net.ParseIP("192.168.1.1")) {
		t.Errorf("snapshot must not contain private addresses")
	}
}

func Test_ipstore_Contains(t *testing.T) {
	testCases := []struct {
		name  string
		cidrs []string
		ip    net.IP
		want  bool
	}{
		{name: "exact /32", cidrs: []string{"1.1.1.1/32"}, ip: net.ParseIP("1.1.1.1"), want: true},
		{name: "other /32", cidrs: []string{"1.1.1.2/32"}, ip: net.ParseIP("1.1.1.1"), want: false},
		{name: "inside /24", cidrs: []string{"1.1.1.0/24"}, ip: net.ParseIP("1.1.1.11"), want: true},
		{name: "outside /24", cidrs: []string{"1.1.1.0/24"}, ip: net.ParseIP("1.1.2.1"), want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ips := newIPStore("", time.Hour)
			ips.Store(mustParseCIDRs(t, tc.cidrs))

			if got := ips.Contains(tc.ip); got != tc.want {
				t.Errorf("ipstore.Contains() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIPStoreUpdate(t *testing.T) {
	tests := []struct {
		name          string
		status        int
		body          string
		expectedCIDRs []string // nil means "unchanged from the fallback"
		expectedError bool
	}{
		{
			name:          "Valid response",
			status:        http.StatusOK,
			body:          validResponse,
			expectedCIDRs: []string{"120.52.22.96/27", "205.251.249.0/24", "180.163.57.128/26", "13.113.196.64/26", "13.113.203.0/24", "52.199.127.192/26"},
		},
		{
			name:          "Invalid JSON keeps current list",
			status:        http.StatusOK,
			body:          `{"CLOUDFRONT_GLOBAL_IP_LIST": ["120.52.22.96/27"`,
			expectedError: true,
		},
		{
			name:          "Empty lists keep current list",
			status:        http.StatusOK,
			body:          `{"CLOUDFRONT_GLOBAL_IP_LIST": [], "CLOUDFRONT_REGIONAL_EDGE_IP_LIST": []}`,
			expectedError: true,
		},
		{
			name:          "Missing regional edge list keeps current list",
			status:        http.StatusOK,
			body:          `{"CLOUDFRONT_GLOBAL_IP_LIST": ["120.52.22.96/27"]}`,
			expectedError: true,
		},
		{
			name:          "Missing global list keeps current list",
			status:        http.StatusOK,
			body:          `{"CLOUDFRONT_REGIONAL_EDGE_IP_LIST": ["13.113.196.64/26"]}`,
			expectedError: true,
		},
		{
			name:          "One empty list keeps current list",
			status:        http.StatusOK,
			body:          `{"CLOUDFRONT_GLOBAL_IP_LIST": ["120.52.22.96/27"], "CLOUDFRONT_REGIONAL_EDGE_IP_LIST": []}`,
			expectedError: true,
		},
		{
			name:          "Invalid CIDR keeps current list",
			status:        http.StatusOK,
			body:          `{"CLOUDFRONT_GLOBAL_IP_LIST": ["not-a-cidr"], "CLOUDFRONT_REGIONAL_EDGE_IP_LIST": ["13.113.196.64/26"]}`,
			expectedError: true,
		},
		{
			name:          "Server error keeps current list",
			status:        http.StatusServiceUnavailable,
			body:          "",
			expectedError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := serve(t, tt.status, tt.body)
			ips := newIPStore(server.URL, time.Hour)
			before := storedCIDRs(t, ips)

			err := ips.Update(context.Background())
			if (err != nil) != tt.expectedError {
				t.Fatalf("Update() error = %v, expectedError %v", err, tt.expectedError)
			}

			got := storedCIDRs(t, ips)
			want := tt.expectedCIDRs
			if want == nil {
				want = before
			}
			if len(got) != len(want) {
				t.Fatalf("expected %d CIDRs, got %d", len(want), len(got))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("CIDR %d: expected %s, got %s", i, want[i], got[i])
				}
			}
		})
	}
}

// TestIPStoreUpdateTimeout reproduces the production failure: the CloudFront API
// does not answer in time. The update must fail without touching the list.
func TestIPStoreUpdateTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write([]byte(validResponse))
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})

	ips := newIPStore(server.URL, time.Hour)
	ips.timeout = 50 * time.Millisecond
	before := len(storedCIDRs(t, ips))

	if err := ips.Update(context.Background()); err == nil {
		t.Fatal("expected a timeout error")
	}
	if got := len(storedCIDRs(t, ips)); got != before {
		t.Fatalf("expected list unchanged (%d ranges), got %d", before, got)
	}
}

func TestIPStoreRunRetriesUntilSuccess(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(validResponse))
	}))
	t.Cleanup(server.Close)

	ips := newIPStore(server.URL, time.Hour)
	ips.minBackoff = 10 * time.Millisecond
	ips.maxBackoff = 40 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ips.run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(storedCIDRs(t, ips)) == 6 {
			if got := calls.Load(); got < 3 {
				t.Fatalf("expected at least 3 attempts, got %d", got)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("store not updated after retries; attempts=%d", calls.Load())
}

func TestIPStoreRunRefreshesPeriodically(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(validResponse))
	}))
	t.Cleanup(server.Close)

	ips := newIPStore(server.URL, 20*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	go ips.run(ctx)

	time.Sleep(150 * time.Millisecond)
	cancel()

	if got := calls.Load(); got < 3 {
		t.Fatalf("expected repeated refreshes, got %d calls", got)
	}
}

// TestLowerRefreshIntervalWakesLoop checks that a shorter interval applies at
// once instead of after the wait computed from the old, longer interval.
func TestLowerRefreshIntervalWakesLoop(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(validResponse))
	}))
	t.Cleanup(server.Close)

	ips := newIPStore(server.URL, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ips.run(ctx)

	deadline := time.Now().Add(time.Second)
	for calls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected the initial fetch, got %d calls", calls.Load())
	}

	ips.lowerRefreshInterval(20 * time.Millisecond)
	time.Sleep(150 * time.Millisecond)
	if got := calls.Load(); got < 3 {
		t.Fatalf("expected the shorter interval to apply immediately, got %d calls", got)
	}
}

func TestSharedStore(t *testing.T) {
	server := serve(t, http.StatusOK, validResponse)

	first := sharedStore(server.URL, time.Hour)
	second := sharedStore(server.URL, time.Minute)
	if first != second {
		t.Fatal("expected one shared store per API URL")
	}
	if got := first.interval(); got != time.Minute {
		t.Errorf("expected the shorter interval to win, got %s", got)
	}
	sharedStore(server.URL, 2*time.Hour)
	if got := first.interval(); got != time.Minute {
		t.Errorf("a longer interval must not raise the shared interval, got %s", got)
	}
}

func TestCloudFrontGate_ServeHTTP(t *testing.T) {
	tests := []struct {
		name           string
		remoteAddr     string
		cidrs          []string
		allowedIPs     []string
		expectedStatus int
	}{
		{name: "CloudFront IP", remoteAddr: "173.245.48.1:12345", cidrs: []string{"173.245.48.0/20"}, expectedStatus: http.StatusOK},
		{name: "Other IP", remoteAddr: "192.168.1.1:12345", cidrs: []string{"173.245.48.0/20"}, expectedStatus: http.StatusForbidden},
		{name: "Invalid IP format", remoteAddr: "invalid-ip", cidrs: []string{"173.245.48.0/20"}, expectedStatus: http.StatusForbidden},
		{name: "Allowed IP", remoteAddr: "192.168.1.1:12345", cidrs: []string{"173.245.48.0/20"}, allowedIPs: []string{"192.168.1.0/24"}, expectedStatus: http.StatusOK},
		{name: "Allowed IP of another instance", remoteAddr: "10.0.0.1:12345", cidrs: []string{"173.245.48.0/20"}, allowedIPs: []string{"192.168.1.0/24"}, expectedStatus: http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nextHandler := http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				rw.WriteHeader(http.StatusOK)
			})

			ips := newIPStore("", time.Hour)
			ips.Store(mustParseCIDRs(t, tt.cidrs))

			cf := &CloudFrontGate{
				ips:        ips,
				next:       nextHandler,
				allowedIPs: mustParseCIDRs(t, tt.allowedIPs),
			}

			req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)
			req.RemoteAddr = tt.remoteAddr
			rw := httptest.NewRecorder()

			cf.ServeHTTP(rw, req)

			if rw.Code != tt.expectedStatus {
				t.Errorf("Expected status %d, got %d", tt.expectedStatus, rw.Code)
			}
		})
	}
}

func TestNewCloudFrontGate(t *testing.T) {
	tests := []struct {
		name          string
		config        *Config
		expectedError bool
	}{
		{name: "Valid config", config: &Config{RefreshInterval: "1m", AllowedIPs: []string{"173.245.48.0/20", "192.168.1.1"}}},
		{name: "Default config", config: CreateConfig()},
		{name: "Invalid refresh interval", config: &Config{RefreshInterval: "invalid"}, expectedError: true},
		{name: "Refresh interval below minimum", config: &Config{RefreshInterval: "0s"}, expectedError: true},
		{name: "Invalid allowed IPs", config: &Config{RefreshInterval: "1m", AllowedIPs: []string{"invalid-ip"}}, expectedError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nextHandler := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {})

			cfHandler, err := New(context.Background(), nextHandler, tt.config, "test")
			if tt.expectedError {
				if err == nil {
					t.Errorf("Expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			cf, ok := cfHandler.(*CloudFrontGate)
			if !ok {
				t.Fatalf("New() = %v", cfHandler)
			}
			if cf.next == nil {
				t.Errorf("Expected next handler, got nil")
			}
			if cf.ips == nil {
				t.Errorf("Expected an IP store, got nil")
			}
			if len(cf.allowedIPs) != len(tt.config.AllowedIPs) {
				t.Errorf("Expected %d allowed IPs, got %d", len(tt.config.AllowedIPs), len(cf.allowedIPs))
			}
		})
	}
}

// TestNewDoesNotDependOnTheNetwork is the regression test for the production
// incident: New must succeed promptly and admit CloudFront traffic even when
// the CloudFront API hangs.
func TestNewDoesNotDependOnTheNetwork(t *testing.T) {
	release := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		hanging.Close()
	})

	original := cfAPIURL
	cfAPIURL = hanging.URL
	t.Cleanup(func() { cfAPIURL = original })

	start := time.Now()
	handler, err := New(context.Background(), http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusOK)
	}), CreateConfig(), "hanging")
	if err != nil {
		t.Fatalf("New() must not fail when the CloudFront API hangs: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("New() blocked for %s", elapsed)
	}

	req := httptest.NewRequest(http.MethodGet, "http://example.com", nil)
	req.RemoteAddr = "13.32.1.1:443" // inside 13.32.0.0/15 in the snapshot
	rw := httptest.NewRecorder()
	handler.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK {
		t.Fatalf("expected CloudFront traffic to pass using the snapshot, got %d", rw.Code)
	}

	req.RemoteAddr = "198.51.100.7:443"
	rw = httptest.NewRecorder()
	handler.ServeHTTP(rw, req)
	if rw.Code != http.StatusForbidden {
		t.Fatalf("expected non-CloudFront traffic to be rejected, got %d", rw.Code)
	}
}
