package plugin

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paularlott/jsonrpc"
	"github.com/paularlott/logger"
	"github.com/paularlott/scriptling/build"
	"github.com/paularlott/scriptling/extlibs/fssecurity"
)

// TransportMode restricts which plugin transport protocols a Manager or scope
// will accept when LoadPath or LoadURL is called.
type TransportMode int

const (
	// TransportAll permits both stdio/executable and HTTP(S) plugins (default).
	TransportAll TransportMode = iota
	// TransportHTTP permits only HTTP(S) endpoints; loading executables fails.
	TransportHTTP
	// TransportStdio permits only stdio executables; loading HTTP URLs fails.
	TransportStdio
	// TransportNone permits neither: LoadPlugin, LoadPath, LoadURL, LoadPlugins
	// and Unload all fail on a scope set to this mode. Plugins already loaded
	// on an ancestor manager remain fully visible and callable through the
	// scope (List, Get, and the control library's list/describe/call_function/
	// batch_call/call_method all still work) — only the ability to change the
	// loaded set is removed. Use this to expose admin-loaded plugins to
	// scripts without letting scripts load or unload plugins themselves.
	TransportNone
)

// DefaultHandshakeTimeout caps how long handshake() will wait for the plugin
// protocol handshake to complete. It bounds detection of broken or
// unresponsive plugins while still tolerating slow subprocess startup under
// load (cold container starts, network filesystems, parallel test execution).
// The caller's context deadline always takes precedence if it is shorter.
const DefaultHandshakeTimeout = 15 * time.Second

// ScopeOption configures a scoped Manager created by NewScope.
type ScopeOption func(*Manager)

// DefaultMaxParallelPluginLoads caps how many plugin processes are started
// concurrently. Process spawn plus handshake dominates load time, so batches
// start in parallel, but an unbounded burst of subprocesses would hurt
// constrained hosts more than sequential loading helps them.
const DefaultMaxParallelPluginLoads = 5

// ErrManagerClosed is returned by Manager load operations after shutdown has
// begun. A closed Manager is terminal and cannot be used to load more plugins.
var ErrManagerClosed = errors.New("plugin manager closed")

type Manager struct {
	parent                *Manager
	transportMode         TransportMode
	httpTransport         http.RoundTripper // shared pooled TLS-verified transport
	httpInsecureTransport http.RoundTripper // shared pooled TLS-skip-verify transport
	// execPaths optionally restricts which executable paths LoadPlugin,
	// LoadPath and directory discovery may spawn on this scope. nil (the
	// default) means unrestricted — set via WithExecPaths on a scope meant
	// for script-driven dynamic loading, while the boot-time parent manager
	// that pre-loads trusted plugins stays unrestricted.
	execPaths *fssecurity.Config

	dirs                   []string
	clients                map[string]*Client
	warnings               []string
	crashHandler           func(name string, err error)
	logger                 logger.Logger
	maxParallelPluginLoads int
	// policy is handed to every plugin this manager handshakes with. Set
	// via SetPolicy before Load; scopes inherit it through the parent chain.
	policy *Policy

	// Lifecycle state is guarded by mu. closed is set before Close waits for
	// activeLoads, so beginLoad cannot race a new operation into that wait.
	// loadsDone is closed exactly while activeLoads is zero; closeDone is
	// closed after the one shutdown owner has closed every registered client.
	closed      bool
	activeLoads int
	loadsDone   chan struct{}
	closeDone   chan struct{}
	closeErr    error

	mu sync.RWMutex
}

// NewManager creates an empty plugin manager. If log is not nil, plugin log
// records emitted through Logger(ctx) are forwarded to it. If crashHandler is
// provided, it is called when a loaded plugin process exits unexpectedly.
func NewManager(log logger.Logger, crashHandler ...func(name string, err error)) *Manager {
	manager := &Manager{
		clients:                make(map[string]*Client),
		logger:                 log,
		maxParallelPluginLoads: DefaultMaxParallelPluginLoads,
		httpTransport:          newSharedHTTPTransport(false),
		httpInsecureTransport:  newSharedHTTPTransport(true),
		loadsDone:              closedSignal(),
		closeDone:              make(chan struct{}),
	}
	if len(crashHandler) > 0 {
		manager.crashHandler = crashHandler[0]
	}
	return manager
}

func closedSignal() chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

// beginLoad admits one public load operation while the Manager is open. The
// increment and Close's terminal state transition share mu, so Close cannot
// begin waiting while an unaccounted operation increments activeLoads.
func (m *Manager) beginLoad() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrManagerClosed
	}
	if m.activeLoads == 0 {
		m.loadsDone = make(chan struct{})
	}
	m.activeLoads++
	return nil
}

func (m *Manager) endLoad() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activeLoads--
	if m.activeLoads == 0 {
		close(m.loadsDone)
	}
}

// SetMaxParallelPluginLoads caps how many plugin processes are started
// concurrently by Load and LoadPlugins. Values below 1 mean one at a time;
// the default is DefaultMaxParallelPluginLoads. Registration order is the
// input order whatever the cap, so name collisions resolve identically to
// sequential loading.
func (m *Manager) SetMaxParallelPluginLoads(n int) {
	if n < 1 {
		n = 1
	}
	m.mu.Lock()
	m.maxParallelPluginLoads = n
	m.mu.Unlock()
}

func (m *Manager) parallelLoadLimit() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.maxParallelPluginLoads < 1 {
		return 1
	}
	return m.maxParallelPluginLoads
}

// newSharedHTTPTransport returns a pooled, HTTP/2-capable transport. When
// insecureSkipVerify is true the transport skips TLS certificate validation —
// intended for development against self-signed certificates only.
func newSharedHTTPTransport(insecureSkipVerify bool) *http.Transport {
	tlsCfg := &tls.Config{
		InsecureSkipVerify: insecureSkipVerify, //nolint:gosec // intentional when insecureSkipVerify=true
	}
	if !insecureSkipVerify {
		tlsCfg.MinVersion = tls.VersionTLS12
	}
	return &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig:       tlsCfg,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// WithTransport sets the transport restriction for a scoped Manager. Use
// TransportHTTP to permit only HTTP(S) plugins, TransportStdio for only
// stdio executables, or TransportAll (default) to allow both.
func WithTransport(mode TransportMode) ScopeOption {
	return func(m *Manager) { m.transportMode = mode }
}

// WithHTTPTransport overrides the transport a scope uses for every HTTP(S)
// plugin call — the initial LoadURL handshake and every later call_function/
// batch_call/call_method RPC alike, since both draw from the same
// httpTransportFor lookup. Use this to route HTTP(S) plugin loading through a
// policy-enforcing transport (e.g. one built from a network allow/deny list)
// instead of the Manager's default pooled transport.
//
// Takes an http.RoundTripper rather than a concrete *http.Transport
// deliberately: a policy guard's own client transport (such as
// netsecurity.Guard.HTTPClient's transport) typically wraps dialing *and*
// upfront URL validation (scheme, host allow/deny lists, IP-literal
// handling) in a RoundTripper, not just a custom net.Dialer — passing only
// the inner dial-level transport would silently drop that upfront
// validation and enforce nothing beyond per-connection IP checks.
//
// The same transport is used regardless of a caller's insecure_skip_tls
// request: this is a one-way ratchet, never less safe than what was asked
// for, so a policy-enforcing transport stays enforced even if a script (or
// an admin's LoadURL call) asks to skip TLS verification.
func WithHTTPTransport(transport http.RoundTripper) ScopeOption {
	return func(m *Manager) {
		m.httpTransport = transport
		m.httpInsecureTransport = transport
	}
}

// WithExecPaths restricts which executable paths this scope's LoadPlugin,
// LoadPath, and directory discovery (Load) may spawn — the resolved
// absolute path must satisfy cfg.IsPathAllowed. This is the stdio/exec
// counterpart to WithHTTPTransport: a scope for script-driven dynamic
// loading can permit executables, but only from paths the host chose,
// rather than the all-or-nothing TransportStdio/TransportNone choice alone.
//
// Pass nil (or omit this option) for unrestricted exec loading — the
// default, and the right choice for a boot-time parent manager that
// pre-loads whatever the host application trusts. A non-nil cfg with an
// empty AllowedPaths denies every executable path, matching
// fssecurity.Config's own nil-vs-empty convention used everywhere else in
// this codebase.
//
// This does not affect HTTP(S) loading at all — combine with WithTransport
// and WithHTTPTransport for independent control over both.
func WithExecPaths(cfg *fssecurity.Config) ScopeOption {
	return func(m *Manager) { m.execPaths = cfg }
}

// NewScope creates a child Manager that inherits the logger, shared HTTP
// transports, transport mode, and exec-path restriction from this Manager.
// Plugins loaded into the scope are invisible to the parent and to other
// scopes. When the scope is closed, only its locally loaded plugins are
// unloaded; the parent's plugins are unaffected.
//
// Inheriting transportMode/execPaths matters: without it, a nested scope
// created with no options would silently be *more* permissive than its
// parent (TransportAll, unrestricted exec paths) regardless of how
// restricted the parent was — the opposite of what "scoping down" should
// mean. opts can still loosen or tighten further, same as any other
// ScopeOption.
//
// Calling Get or List on the scope chains to the parent for fallback: the
// scope sees its own plugins first and parent plugins where there is no clash.
//
// The scope does not inherit the parent's dirs or crash handler.
func (m *Manager) NewScope(opts ...ScopeOption) *Manager {
	m.mu.RLock()
	log := m.logger
	m.mu.RUnlock()
	scope := &Manager{
		parent:                 m,
		clients:                make(map[string]*Client),
		logger:                 log,
		maxParallelPluginLoads: m.parallelLoadLimit(),
		httpTransport:          m.httpTransport,         // shared — connections pooled with parent
		httpInsecureTransport:  m.httpInsecureTransport, // shared — connections pooled with parent
		transportMode:          m.transportMode,         // inherited — see doc comment above
		execPaths:              m.execPaths,             // inherited — see doc comment above
		loadsDone:              closedSignal(),
		closeDone:              make(chan struct{}),
	}
	for _, opt := range opts {
		opt(scope)
	}
	return scope
}

// httpTransportFor returns the appropriate shared transport for the given TLS
// skip-verify preference. Both transports are pooled and shared with child
// scopes so connections are reused across executions.
func (m *Manager) httpTransportFor(insecureSkipTLS bool) http.RoundTripper {
	if insecureSkipTLS {
		return m.httpInsecureTransport
	}
	return m.httpTransport
}

// AddDir adds a directory whose executable files should be loaded as plugins.
func (m *Manager) AddDir(dir string) {
	if dir != "" {
		m.mu.Lock()
		m.dirs = append(m.dirs, dir)
		m.mu.Unlock()
	}
}

// PluginSpec names one plugin to load: an executable path with optional
// command-line arguments and environment entries, or an http(s) URL of a
// remote JSON-RPC plugin server. Env entries are KEY=VALUE strings layered
// on top of the inherited environment (existing keys are overridden); they
// apply to executables only, an HTTP server owns its own environment.
// Headers ride every HTTP request (e.g. Authorization for a bearer token).
// Insecure skips TLS certificate verification for https URLs.
type PluginSpec struct {
	Path     string
	Args     []string
	Env      []string
	Headers  map[string]string
	Insecure bool
}

// LoadPlugins starts each executable plugin, at most
// SetMaxParallelPluginLoads at a time, and registers them in the order the
// specs are given: a library name declared by two plugins resolves to the
// first spec, exactly as sequential loading resolves it. The first failed
// start (in spec order) is returned as an error; plugins started before it
// are kept. Embedders use this (or Load) for capped parallel loading.
func (m *Manager) LoadPlugins(ctx context.Context, specs []PluginSpec) error {
	if err := m.beginLoad(); err != nil {
		return err
	}
	defer m.endLoad()

	results := m.startBatch(ctx, specs)
	for i, result := range results {
		if result.err != nil {
			// startBatch started every spec, so the specs after the failure
			// hold live clients this loop never reaches: close them, or they
			// are orphaned subprocesses.
			m.closeUnregistered(results[i+1:])
			return fmt.Errorf("plugin %s failed to load: %w", result.spec.Path, result.err)
		}
		if err := m.registerLoaded(result); err != nil {
			m.closeUnregistered(results[i+1:])
			return err
		}
	}
	return nil
}

// closeUnregistered releases clients that startBatch started but a failing
// batch never registered. The failing client itself is already closed by its
// own path (startClient on handshake failure, registerLoaded on conflict).
func (m *Manager) closeUnregistered(results []batchResult) {
	for _, result := range results {
		if result.client != nil {
			_ = result.client.Close()
		}
	}
}

type batchResult struct {
	spec   PluginSpec
	client *Client
	err    error
}

// startBatch starts the given plugins concurrently, capped, and returns one
// result per spec in input order. An http(s) spec connects to the remote
// JSON-RPC plugin server; anything else resolves to an executable and is
// spawned with its arguments and environment. Failures are per spec, so one
// bad plugin never fails the batch; the caller decides whether to warn or
// propagate.
func (m *Manager) startBatch(ctx context.Context, specs []PluginSpec) []batchResult {
	limit := m.parallelLoadLimit()
	if limit > len(specs) {
		limit = len(specs)
	}
	results := make([]batchResult, len(specs))
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, spec := range specs {
		wg.Add(1)
		go func(i int, spec PluginSpec) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			client, err := m.startOne(ctx, spec)
			results[i] = batchResult{spec: spec, client: client, err: err}
		}(i, spec)
	}
	wg.Wait()
	return results
}

// startOne starts a single spec: handshake an http(s) plugin server, or
// resolve and spawn an executable with its args and environment.
func (m *Manager) startOne(ctx context.Context, spec PluginSpec) (*Client, error) {
	if m.transportMode == TransportNone {
		return nil, fmt.Errorf("plugin loading is disabled in this scope")
	}
	if isHTTPURL(spec.Path) {
		if m.transportMode == TransportStdio {
			return nil, fmt.Errorf("http/https plugins are not permitted in this scope (stdio only)")
		}
		return newHTTPClient(ctx, spec.Path, spec.Insecure, true, m.httpTransportFor(spec.Insecure), m.policySnapshot(), spec.Headers)
	}
	if m.transportMode == TransportHTTP {
		return nil, fmt.Errorf("stdio/executable plugins are not permitted in this scope (http/https only)")
	}
	resolvedPath, err := resolveExecutablePath(spec.Path)
	if err != nil {
		return nil, err
	}
	if err := m.checkExecPath(resolvedPath); err != nil {
		return nil, err
	}
	return startClient(ctx, resolvedPath, spec.Args, spec.Env, m.policySnapshot())
}

// registerLoaded attaches one started plugin to the manager. It returns an
// error when the declared library name is already taken (the LoadPlugin
// contract); directory discovery warns instead, via registerBatch.
func (m *Manager) registerLoaded(result batchResult) error {
	client := result.client
	m.mu.RLock()
	client.setLogger(m.logger)
	m.mu.RUnlock()
	name := client.Metadata().Name

	m.mu.Lock()
	// Close wins atomically over publication. The operation remains accounted
	// for until its caller returns, and ownership of a rejected client stays
	// here so the started process cannot escape shutdown.
	if m.closed {
		m.mu.Unlock()
		_ = client.Close()
		return ErrManagerClosed
	}
	// Re-check under the write lock: a concurrent load may have won the race.
	for _, existing := range m.clients {
		if existing.Path() == result.spec.Path {
			m.mu.Unlock()
			_ = client.Close()
			return nil
		}
	}
	if _, exists := m.clients[name]; exists {
		m.mu.Unlock()
		_ = client.Close()
		return fmt.Errorf("plugin name %s already in use", name)
	}
	m.clients[name] = client
	m.mu.Unlock()
	m.installCrashHandler(name, client)
	return nil
}

// registerBatch registers started plugins in batch order, the order they
// were collected in, so duplicate names resolve to the first path and
// failures become warnings: one bad plugin never blocks the rest of a
// directory.
func (m *Manager) registerBatch(results []batchResult) error {
	for i, result := range results {
		if result.err != nil {
			m.addWarning("plugin %s failed to load: %v", result.spec.Path, result.err)
			continue
		}
		if err := m.registerLoaded(result); err != nil {
			if errors.Is(err, ErrManagerClosed) {
				m.closeUnregistered(results[i+1:])
				return ErrManagerClosed
			}
			if result.client != nil {
				m.addWarning("plugin %s ignored: duplicate library %s", result.spec.Path, result.client.Metadata().Name)
			} else {
				m.addWarning("plugin %s ignored: %v", result.spec.Path, err)
			}
			continue
		}
	}
	return nil
}

// Load eagerly starts all executable plugins in configured plugin directories.
// The starts run concurrently, capped at SetMaxParallelPluginLoads, while
// registration stays in directory order so naming behaves exactly as
// sequential loading: the first executable declaring a library name wins.
func (m *Manager) Load(ctx context.Context) error {
	if err := m.beginLoad(); err != nil {
		return err
	}
	defer m.endLoad()

	m.mu.RLock()
	dirs := append([]string(nil), m.dirs...)
	m.mu.RUnlock()

	var specs []PluginSpec
	seen := make(map[string]bool)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			m.addWarning("plugin dir %s: %v", dir, err)
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			info, err := entry.Info()
			if err != nil {
				m.addWarning("plugin %s: %v", path, err)
				continue
			}
			if info.Mode()&0111 == 0 {
				continue
			}
			// Skip executables already loaded explicitly (e.g. via LoadPlugin):
			// identity is the resolved path, and the explicit instance — with
			// its arguments — is the one that must win.
			absPath := path
			if abs, err := filepath.Abs(path); err == nil {
				absPath = abs
			}
			m.mu.RLock()
			alreadyLoaded := false
			for _, existing := range m.clients {
				if existing.Path() == path || existing.Path() == absPath {
					alreadyLoaded = true
					break
				}
			}
			m.mu.RUnlock()
			if alreadyLoaded {
				continue
			}
			// The same executable can appear in several dirs; loading it once
			// is enough.
			if seen[absPath] {
				continue
			}
			seen[absPath] = true
			specs = append(specs, PluginSpec{Path: path})
		}
	}
	return m.registerBatch(m.startBatch(ctx, specs))
}

// LoadPlugin starts a single executable plugin, performing the plugin protocol
// handshake, and registers it under the library name it declares — the same
// naming rule directory discovery uses, so a plugin behaves identically
// however it is loaded. args, if non-empty, are passed as command-line
// arguments to the executable.
//
// Executable identity is the resolved absolute path: loading an executable
// that is already registered (e.g. discovered earlier via LoadPath or an
// explicit load ahead of a --plugin-dir scan) returns the existing client.
func (m *Manager) LoadPlugin(ctx context.Context, path string, args []string) (*Client, error) {
	if err := m.beginLoad(); err != nil {
		return nil, err
	}
	defer m.endLoad()

	if m.transportMode == TransportNone {
		return nil, fmt.Errorf("plugin loading is disabled in this scope")
	}
	if isHTTPURL(path) {
		return nil, fmt.Errorf("LoadPlugin requires an executable path; use LoadURL for http(s) plugins")
	}
	if m.transportMode == TransportHTTP {
		return nil, fmt.Errorf("stdio/executable plugins are not permitted in this scope (http/https only)")
	}
	resolvedPath, err := resolveExecutablePath(path)
	if err != nil {
		return nil, err
	}
	if err := m.checkExecPath(resolvedPath); err != nil {
		return nil, err
	}

	m.mu.Lock()
	for _, existing := range m.clients {
		if existing.Path() == resolvedPath {
			m.mu.Unlock()
			return existing, nil
		}
	}
	m.mu.Unlock()

	client, err := startClient(ctx, resolvedPath, args, nil, m.policySnapshot())
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	client.setLogger(m.logger)
	m.mu.RUnlock()
	name := client.Metadata().Name

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = client.Close()
		return nil, ErrManagerClosed
	}
	// Re-check under the write lock: a concurrent load may have won the race.
	for _, existing := range m.clients {
		if existing.Path() == resolvedPath {
			m.mu.Unlock()
			_ = client.Close()
			return existing, nil
		}
	}
	if _, exists := m.clients[name]; exists {
		m.mu.Unlock()
		_ = client.Close()
		return nil, fmt.Errorf("plugin name %s already in use", name)
	}
	m.clients[name] = client
	m.mu.Unlock()
	m.installCrashHandler(name, client)
	return client, nil
}

// LoadPath starts a single executable, or connects to an http(s) JSON-RPC
// endpoint, and registers it under name. Executable identity is by absolute
// path; HTTP identity is by URL.
//
// If scriptling is true, the plugin protocol handshake is performed and the
// client can be driven through CallFunction / CallMethod / call_function /
// call_method. If scriptling is false, the handshake is skipped and
// call_function sends the function name directly as the JSON-RPC method.
//
// args, if non-empty, are passed as command-line arguments to the executable
// (e.g. ["--json-rpc", "./setup.py"] when spawning `scriptling` itself).
//
// name is normalised into the plugin.* namespace (e.g. "widgets" becomes
// "plugin.widgets"); the returned client's Metadata().Name reflects that.
func (m *Manager) LoadPath(ctx context.Context, name, path string, scriptling bool, args []string) (*Client, error) {
	if err := m.beginLoad(); err != nil {
		return nil, err
	}
	defer m.endLoad()

	if m.transportMode == TransportNone {
		return nil, fmt.Errorf("plugin loading is disabled in this scope")
	}

	normalisedName := NormalizeLibraryName(name)
	resolvedPath := path
	isHTTP := isHTTPURL(path)
	var err error
	if !isHTTP {
		resolvedPath, err = resolveExecutablePath(path)
		if err != nil {
			return nil, err
		}
		if err := m.checkExecPath(resolvedPath); err != nil {
			return nil, err
		}
	}

	// Enforce transport restriction for this scope.
	switch m.transportMode {
	case TransportHTTP:
		if !isHTTP {
			return nil, fmt.Errorf("stdio/executable plugins are not permitted in this scope (http/https only)")
		}
	case TransportStdio:
		if isHTTP {
			return nil, fmt.Errorf("http/https plugins are not permitted in this scope (stdio only)")
		}
	}

	// Parent-chain check: a child scope may not shadow a name that already
	// exists in any ancestor. Loading the exact same path under the same name
	// is idempotent and returns the parent's client unchanged. Loading a
	// different path under an already-taken name is an error — the parent's
	// plugin remains the canonical binding for that name.
	if m.parent != nil {
		if parentClient, ok := m.parent.Get(normalisedName); ok {
			if parentClient.Path() == resolvedPath {
				return parentClient, nil // same endpoint — idempotent via parent
			}
			return nil, fmt.Errorf("plugin name %s is already loaded in a parent scope; child scopes cannot shadow parent plugins", normalisedName)
		}
	}

	m.mu.Lock()
	for _, existing := range m.clients {
		if existing.Path() == resolvedPath {
			if existing.Metadata().Name == normalisedName {
				m.mu.Unlock()
				return existing, nil
			}
			m.mu.Unlock()
			return nil, fmt.Errorf("plugin %s already loaded as %s", resolvedPath, existing.Metadata().Name)
		}
	}
	if _, exists := m.clients[normalisedName]; exists {
		m.mu.Unlock()
		return nil, fmt.Errorf("plugin name %s already in use", normalisedName)
	}
	m.mu.Unlock()

	var client *Client
	if isHTTP {
		client, err = newHTTPClient(ctx, resolvedPath, false, scriptling, m.httpTransport, m.policySnapshot())
	} else if scriptling {
		client, err = startClient(ctx, resolvedPath, args, nil, m.policySnapshot())
	} else {
		client, err = spawnClient(ctx, resolvedPath, args, nil)
	}
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	client.setLogger(m.logger)
	m.mu.RUnlock()
	client.SetName(normalisedName)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = client.Close()
		return nil, ErrManagerClosed
	}
	// Re-check under the write lock: a concurrent LoadPath may have won the race.
	for _, existing := range m.clients {
		if existing.Path() == resolvedPath {
			m.mu.Unlock()
			_ = client.Close()
			if existing.Metadata().Name == normalisedName {
				return existing, nil
			}
			return nil, fmt.Errorf("plugin %s already loaded as %s", resolvedPath, existing.Metadata().Name)
		}
	}
	if _, exists := m.clients[normalisedName]; exists {
		m.mu.Unlock()
		_ = client.Close()
		return nil, fmt.Errorf("plugin name %s already in use", normalisedName)
	}
	m.clients[normalisedName] = client
	m.mu.Unlock()
	m.installCrashHandler(normalisedName, client)
	return client, nil
}

// LoadURL connects to an HTTP(S) JSON-RPC endpoint and registers it under name.
// If scriptling is true, the plugin protocol handshake is performed. If
// insecureSkipTLS is true, HTTPS certificate verification is skipped. Optional
// headers are sent with every HTTP request.
func (m *Manager) LoadURL(ctx context.Context, name, rawURL string, scriptling, insecureSkipTLS bool, headers ...map[string]string) (*Client, error) {
	if err := m.beginLoad(); err != nil {
		return nil, err
	}
	defer m.endLoad()

	if m.transportMode == TransportNone {
		return nil, fmt.Errorf("plugin loading is disabled in this scope")
	}
	if !isHTTPURL(rawURL) {
		return nil, fmt.Errorf("plugin URL must use http or https")
	}
	// Enforce transport restriction: stdio-only scopes may not load HTTP plugins.
	if m.transportMode == TransportStdio {
		return nil, fmt.Errorf("http/https plugins are not permitted in this scope (stdio only)")
	}
	normalisedName := NormalizeLibraryName(name)

	// Parent-chain check: same rule as LoadPath — a child scope may not shadow
	// a name that already exists in any ancestor. Same URL under same name is
	// idempotent; different URL under same name is an error.
	if m.parent != nil {
		if parentClient, ok := m.parent.Get(normalisedName); ok {
			if parentClient.Path() == rawURL {
				return parentClient, nil // same endpoint — idempotent via parent
			}
			return nil, fmt.Errorf("plugin name %s is already loaded in a parent scope; child scopes cannot shadow parent plugins", normalisedName)
		}
	}

	m.mu.Lock()
	for _, existing := range m.clients {
		if existing.Path() == rawURL {
			if existing.Metadata().Name == normalisedName {
				m.mu.Unlock()
				return existing, nil
			}
			m.mu.Unlock()
			return nil, fmt.Errorf("plugin %s already loaded as %s", rawURL, existing.Metadata().Name)
		}
	}
	if _, exists := m.clients[normalisedName]; exists {
		m.mu.Unlock()
		return nil, fmt.Errorf("plugin name %s already in use", normalisedName)
	}
	m.mu.Unlock()

	client, err := newHTTPClient(ctx, rawURL, insecureSkipTLS, scriptling, m.httpTransportFor(insecureSkipTLS), m.policySnapshot(), firstHeaderMap(headers))
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	client.setLogger(m.logger)
	m.mu.RUnlock()
	client.SetName(normalisedName)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = client.Close()
		return nil, ErrManagerClosed
	}
	for _, existing := range m.clients {
		if existing.Path() == rawURL {
			m.mu.Unlock()
			_ = client.Close()
			if existing.Metadata().Name == normalisedName {
				return existing, nil
			}
			return nil, fmt.Errorf("plugin %s already loaded as %s", rawURL, existing.Metadata().Name)
		}
	}
	if _, exists := m.clients[normalisedName]; exists {
		m.mu.Unlock()
		_ = client.Close()
		return nil, fmt.Errorf("plugin name %s already in use", normalisedName)
	}
	m.clients[normalisedName] = client
	m.mu.Unlock()
	return client, nil
}

// Unload closes a client registered via LoadPath and removes it from the
// manager. It is intended for runtime-loaded executables; calling Unload on a
// plugin discovered via Load also works but the plugin will not be restarted.
// Returns an error if no client is registered under name (after normalisation).
func (m *Manager) Unload(name string) error {
	if m.transportMode == TransportNone {
		return fmt.Errorf("plugin unloading is disabled in this scope")
	}
	normalized := NormalizeLibraryName(name)
	m.mu.Lock()
	client, ok := m.clients[normalized]
	if ok {
		delete(m.clients, normalized)
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("plugin not found: %s", name)
	}
	return client.Close()
}

// checkExecPath enforces this scope's WithExecPaths restriction, if any,
// against an already-resolved absolute executable path. nil execPaths (the
// default) means unrestricted.
func (m *Manager) checkExecPath(resolvedPath string) error {
	if m.execPaths == nil {
		return nil
	}
	if !m.execPaths.IsPathAllowed(resolvedPath) {
		return fmt.Errorf("plugin executable %q is not in the allowed paths", resolvedPath)
	}
	return nil
}

func resolveExecutablePath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("plugin path is required")
	}
	resolved := path
	if !filepath.IsAbs(path) && !strings.Contains(path, string(filepath.Separator)) {
		found, err := exec.LookPath(path)
		if err != nil {
			return "", err
		}
		resolved = found
	}
	absPath, err := filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	return absPath, nil
}

func isHTTPURL(ref string) bool {
	return strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://")
}

// Close shuts down all loaded plugin processes and clears the local client map.
// For scoped managers this fully releases all locally loaded plugins without
// touching the parent's plugins. Close is safe to call concurrently and more
// than once; every caller waits for the same shutdown and receives its result.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closeDone == nil {
		m.closeDone = make(chan struct{})
	}
	if m.loadsDone == nil {
		m.loadsDone = closedSignal()
	}
	if m.closed {
		done := m.closeDone
		m.mu.Unlock()
		<-done
		m.mu.RLock()
		err := m.closeErr
		m.mu.RUnlock()
		return err
	}

	// The terminal transition and load admission share mu. Once closed is set,
	// no load can increment activeLoads or publish a client. Operations already
	// admitted will observe closed at publication, close any client they started,
	// and finish before loadsDone is closed.
	m.closed = true
	loadsDone := m.loadsDone
	m.mu.Unlock()

	<-loadsDone

	m.mu.Lock()
	clients := make([]*Client, 0, len(m.clients))
	for _, client := range m.clients {
		clients = append(clients, client)
	}
	m.clients = make(map[string]*Client)
	m.mu.Unlock()

	var first error
	for _, client := range clients {
		if err := client.Close(); err != nil && first == nil {
			first = err
		}
	}

	m.mu.Lock()
	m.closeErr = first
	close(m.closeDone)
	m.mu.Unlock()
	return first
}

// Warnings returns non-fatal plugin load warnings collected by the manager.
func (m *Manager) Warnings() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, len(m.warnings))
	copy(out, m.warnings)
	return out
}

// List returns metadata for all loaded plugins sorted by library name.
// If this Manager is a scope, parent plugins are included in the result.
// A child scope cannot load a name that an ancestor already owns, so name
// collisions between local and parent are not possible; the seen-map guard
// is kept as a safety net in case of direct manager manipulation.
func (m *Manager) List() []Metadata {
	// Collect local entries first so we can track which names they cover.
	m.mu.RLock()
	out := make([]Metadata, 0, len(m.clients))
	seen := make(map[string]bool, len(m.clients))
	for name, client := range m.clients {
		out = append(out, client.Metadata())
		seen[name] = true
	}
	m.mu.RUnlock()

	// Merge parent entries that are not shadowed by a local entry.
	if m.parent != nil {
		for _, meta := range m.parent.List() {
			if !seen[meta.Name] {
				out = append(out, meta)
			}
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Health returns loaded plugins whose process or stdio transport is unhealthy.
func (m *Manager) Health() map[string]error {
	m.mu.RLock()
	clients := make(map[string]*Client, len(m.clients))
	for name, client := range m.clients {
		clients[name] = client
	}
	m.mu.RUnlock()

	unhealthy := make(map[string]error)
	for name, client := range clients {
		if err := client.Health(); err != nil {
			unhealthy[name] = err
		}
	}
	return unhealthy
}

// SetCrashHandler installs a callback for loaded plugin processes that exit
// unexpectedly. The handler is not called for normal manager shutdown.
func (m *Manager) SetCrashHandler(handler func(name string, err error)) {
	m.mu.Lock()
	m.crashHandler = handler
	clients := make(map[string]*Client, len(m.clients))
	for name, client := range m.clients {
		clients[name] = client
	}
	m.mu.Unlock()

	for name, client := range clients {
		m.installCrashHandler(name, client)
	}
}

// SetLogger installs the host logger used for log records emitted by plugins.
func (m *Manager) SetLogger(log logger.Logger) {
	m.mu.Lock()
	m.logger = log
	clients := make([]*Client, 0, len(m.clients))
	for _, client := range m.clients {
		clients = append(clients, client)
	}
	m.mu.Unlock()

	for _, client := range clients {
		client.setLogger(log)
	}
}

// SetPolicy sets the security policy delivered to every plugin this manager
// handshakes with. Call it before Load/LoadPlugin/LoadURL — the policy rides
// the handshake, which is the first message on each connection. A nil policy
// (the default) tells plugins the host imposes no restrictions. Scopes created
// earlier still see the policy through the parent chain at handshake time.
func (m *Manager) SetPolicy(policy *Policy) {
	m.mu.Lock()
	m.policy = policy
	m.mu.Unlock()
}

// SetHTTPTransport routes every HTTP(S) plugin load and call through
// transport, so an operator-configured network policy is enforced on plugin
// connections (hosts build one from Policy.Guard). A nil transport leaves the
// manager's default pooled transport in place — the documented unrestricted
// behavior. Like WithHTTPTransport it also replaces the insecure-skip-verify
// transport, so the restriction cannot be dropped by asking to skip TLS
// verification. Call it before Load/LoadURL, alongside SetPolicy.
func (m *Manager) SetHTTPTransport(transport http.RoundTripper) {
	if transport == nil {
		return
	}
	m.mu.Lock()
	m.httpTransport = transport
	m.httpInsecureTransport = transport
	m.mu.Unlock()
}

// SetExecPaths installs an exec-path restriction on this manager after
// construction, so a host that builds the manager (and pre-loads trusted
// plugins) before the operator's --allowed-paths is known can still enforce
// it on later, script-driven plugin.load calls. A nil cfg leaves exec loading
// unrestricted — the documented default — while a non-nil cfg with an empty
// AllowedPaths denies every executable path, matching fssecurity.Config.
func (m *Manager) SetExecPaths(cfg *fssecurity.Config) {
	m.mu.Lock()
	m.execPaths = cfg
	m.mu.Unlock()
}

// policySnapshot returns the effective policy for this manager, walking the
// parent chain when this manager (a scope) has none of its own.
func (m *Manager) policySnapshot() *Policy {
	for mgr := m; mgr != nil; mgr = mgr.parent {
		mgr.mu.RLock()
		policy := mgr.policy
		mgr.mu.RUnlock()
		if policy != nil {
			return policy
		}
	}
	return nil
}

// Get returns a loaded plugin client by short or fully-qualified library name.
// It checks the local map first; if not found and this is a scope with a parent,
// it falls back to the parent (and so on up the chain). Local always wins.
func (m *Manager) Get(name string) (*Client, bool) {
	normalized := NormalizeLibraryName(name)
	m.mu.RLock()
	client, ok := m.clients[normalized]
	m.mu.RUnlock()
	if ok {
		return client, true
	}
	if m.parent != nil {
		return m.parent.Get(name)
	}
	return nil, false
}

func (m *Manager) addWarning(format string, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.warnings = append(m.warnings, fmt.Sprintf(format, args...))
}

func (m *Manager) installCrashHandler(name string, client *Client) {
	if client == nil {
		return
	}
	client.setExitHandler(func(err error) {
		m.mu.RLock()
		handler := m.crashHandler
		m.mu.RUnlock()
		if handler != nil {
			handler(name, err)
		}
	})
}

// NormalizeLibraryName returns the library name a script imports. A bare
// name registers under the plugin namespace ("hello" -> "plugin.hello");
// a dotted name is the author's namespace and is used verbatim
// ("paul.hello", "scriptling.sqlite").
func NormalizeLibraryName(name string) string {
	if strings.Contains(name, ".") {
		return name
	}
	return NamespacePrefix + name
}

// Client is a connection to a loaded plugin. Over stdio it is a bidirectional
// JSON-RPC peer (built on [jsonrpc.Peer]) — outbound calls to the plugin and
// inbound host callbacks (callback.call, host.log) share one stream. Over HTTP
// it is a unidirectional JSON-RPC client (built on [jsonrpc.HTTPTransport]);
// callbacks are not available over HTTP.
type Client struct {
	path     string
	metadata Metadata

	// ownedModules are the companion modules (Schema.Modules) this client
	// registered, so unloading it removes those and no name it did not take.
	ownedModules []string

	handshakeDone bool

	// policy is the host security context sent with the handshake. Set once
	// at creation by the owning Manager; nil means no restrictions.
	policy *Policy

	// Exactly one transport is set: peer for stdio plugins, rpc for HTTP.
	peer *jsonrpc.Peer   // bidirectional stdio transport (outbound + inbound callbacks)
	rpc  *jsonrpc.Client // unidirectional HTTP transport

	// callbackOwners routes an inbound "callback.call" to the in-flight plugin
	// call that registered the callback (stdio only). nil for HTTP clients.
	callbackOwners map[string]*callbackOwner
	mu             sync.Mutex

	// done is closed when the client is closed or the stdio process/transport
	// has gone away, so calls and Health fail fast.
	done      chan struct{}
	doneClose sync.Once

	closing atomic.Bool

	// Exit/crash handling. waitErr holds the subprocess exit error (stdio);
	// exitHandler is the manager-installed crash callback, fired once when the
	// process dies on its own (not during a normal Close).
	stateMu     sync.Mutex
	logger      logger.Logger
	waitErr     error
	exitHandler func(error)
	exitFired   atomic.Bool
}

// callbackOwner ties a registered host callback id to the plugin call that
// registered it, so an inbound callback.call is dispatched to the right
// callbackSet with the right (evaluator-bearing) context.
type callbackOwner struct {
	set *callbackSet
	ctx context.Context
}

func startClient(ctx context.Context, path string, args []string, extraEnv []string, policy *Policy) (*Client, error) {
	client, err := spawnClient(ctx, path, args, extraEnv)
	if err != nil {
		return nil, err
	}
	client.policy = policy
	if err := client.handshake(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// newHTTPClient creates an HTTP plugin client. The caller is responsible for
// passing the appropriate transport (see Manager.httpTransportFor); no TLS
// policy decisions are made here. Pass nil to fall back to http.DefaultTransport.
func newHTTPClient(ctx context.Context, rawURL string, insecureSkipTLS bool, handshake bool, transport http.RoundTripper, policy *Policy, headers ...map[string]string) (*Client, error) {
	// Credentials in the URL (http://user:pass@host) become the Basic auth
	// header; an explicit Authorization header supplied by the caller wins.
	// The transport gets the URL without the userinfo so it never leaks into
	// the request line or Host header.
	transportURL, basicAuth := splitURLCredentials(rawURL)
	allHeaders := firstHeaderMap(headers)
	if basicAuth != "" && !hasAuthorizationHeader(allHeaders) {
		if allHeaders == nil {
			allHeaders = map[string]string{}
		} else {
			allHeaders = copyHeaders(allHeaders)
		}
		allHeaders["Authorization"] = basicAuth
	}
	opts := []jsonrpc.HTTPOption{jsonrpc.WithHTTPClient(&http.Client{Transport: transportOrDefault(transport)})}
	for key, value := range allHeaders {
		opts = append(opts, jsonrpc.WithHeader(key, value))
	}
	client := &Client{
		path:   rawURL,
		policy: policy,
		rpc:    jsonrpc.NewClient(jsonrpc.NewHTTPTransport(transportURL, opts...)),
		done:   make(chan struct{}),
	}
	if handshake {
		if err := client.handshake(ctx); err != nil {
			_ = client.Close()
			return nil, err
		}
	}
	return client, nil
}

func transportOrDefault(t http.RoundTripper) http.RoundTripper {
	if t != nil {
		return t
	}
	return http.DefaultTransport
}

// splitURLCredentials extracts user:pass@ from a URL as a Basic auth header
// value and returns the URL without the userinfo. A URL without credentials,
// or one that does not parse, passes through unchanged with an empty header.
func splitURLCredentials(rawURL string) (string, string) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User == nil {
		return rawURL, ""
	}
	username := parsed.User.Username()
	password, _ := parsed.User.Password()
	credentials := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	parsed.User = nil
	return parsed.String(), "Basic " + credentials
}

func hasAuthorizationHeader(headers map[string]string) bool {
	for key := range headers {
		if strings.EqualFold(key, "authorization") {
			return true
		}
	}
	return false
}

func copyHeaders(headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers)+1)
	for key, value := range headers {
		out[key] = value
	}
	return out
}

func firstHeaderMap(headers []map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	return headers[0]
}

// spawnClient starts an executable as a subprocess wired up as a bidirectional
// JSON-RPC peer over stdio, but does not perform the plugin handshake. Callers
// that want the plugin protocol handshake should use LoadClient (or call
// handshake next); callers that want to skip the handshake may use the returned
// client directly. args, if non-empty, are passed as command-line arguments to
// the executable.
func spawnClient(ctx context.Context, path string, args []string, extraEnv []string) (*Client, error) {
	// The subprocess must outlive any single request context — the evaluation
	// context that reaches load() may be cancelled after the builtin returns.
	// The process lifecycle is managed by the client's Close() (via the peer's
	// close function) and the manager's Close()/Unload(), not by a context.
	client := &Client{
		path:           path,
		callbackOwners: make(map[string]*callbackOwner),
		done:           make(chan struct{}),
	}
	processOpts := []jsonrpc.ProcessOption{
		jsonrpc.WithStderr(os.Stderr),
		jsonrpc.WithOnExit(client.onProcessExit),
		// Peers are told they were spawned by scriptling so multi-role
		// executables can divert a bare invocation to plugin mode (knot
		// checks this instead of requiring a subcommand). Purely additive:
		// peers that don't know it ignore it.
		jsonrpc.WithExtraEnv(PluginPeerEnv + "=" + build.Version),
	}
	// Caller-supplied environment (e.g. --plugin-env) layers on top of the
	// inherited environment and may override existing keys.
	for _, entry := range extraEnv {
		if entry != "" {
			processOpts = append(processOpts, jsonrpc.WithExtraEnv(entry))
		}
	}
	server := newPluginPeerServer(client)
	peer, err := jsonrpc.NewProcessPeer(path, args, server, processOpts...)
	if err != nil {
		return nil, err
	}
	client.peer = peer
	return client, nil
}

// LoadClient spawns an executable and performs the plugin protocol handshake.
// The returned client has Metadata populated from the handshake result.
// args, if non-empty, are passed as command-line arguments to the executable.
// A standalone client carries no host security policy; managers that want one
// delivered should load through a Manager with SetPolicy.
func LoadClient(ctx context.Context, path string, args []string) (*Client, error) {
	return startClient(ctx, path, args, nil, nil)
}

// LoadClientFromIO connects to a plugin server over an existing bidirectional
// stream and performs the plugin protocol handshake. Use this when the server
// is already running and accessible via in-process pipes (e.g. tests, embedded
// servers). The caller is responsible for closing in/out when done.
func LoadClientFromIO(ctx context.Context, in io.ReadCloser, out io.WriteCloser) (*Client, error) {
	client := &Client{
		path:           "<pipe>",
		callbackOwners: make(map[string]*callbackOwner),
		done:           make(chan struct{}),
	}
	client.peer = jsonrpc.NewPeer(in, out, newPluginPeerServer(client), jsonrpc.WithPeerCloseFunc(func() error {
		// Closing the write end signals EOF to the server's reader (the original
		// client closed stdin here), so a stdio server's RunIO returns.
		return out.Close()
	}))
	go func() { _ = client.peer.Serve() }()
	// No subprocess to reap: treat reader EOF as the end of the client.
	go func() {
		<-client.peer.Done()
		client.markDone()
	}()
	if err := client.handshake(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// SpawnClient spawns an executable without performing the plugin handshake.
// The caller is responsible for any handshake exchange via Call.
// args, if non-empty, are passed as command-line arguments to the executable.
func SpawnClient(ctx context.Context, path string, args []string) (*Client, error) {
	return spawnClient(ctx, path, args, nil)
}

// handshake performs the scriptling plugin protocol handshake and populates the
// client metadata from the result. It is a no-op if the protocol/transport are
// already negotiated.
func (c *Client) handshake(ctx context.Context) error {
	// Honor the caller's deadline when it is shorter than the default; only
	// apply DefaultHandshakeTimeout when the caller provided no bound.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultHandshakeTimeout)
		defer cancel()
	}

	var result handshakeResult
	if err := c.call(ctx, "scriptling.handshake", handshakeParams{
		Protocol:     ProtocolVersion,
		Host:         "scriptling",
		HostVersion:  build.Version,
		Transports:   []string{"json"},
		Capabilities: []string{"remote_objects"},
		Policy:       c.policy,
	}, nil, &result); err != nil {
		return err
	}
	if result.Protocol != ProtocolVersion {
		return fmt.Errorf("unsupported protocol %q", result.Protocol)
	}
	if result.Transport != "json" {
		return fmt.Errorf("unsupported transport %q", result.Transport)
	}
	c.metadata = Metadata{
		Name:         NormalizeLibraryName(result.Library.Name),
		Version:      result.Library.Version,
		Description:  result.Library.Description,
		Transport:    result.Transport,
		Capabilities: result.Capabilities,
		Scheme:       result.Scheme,
		Schema:       result.Schema,
		Custom:       result.Library.Custom,
	}
	c.handshakeDone = true
	return nil
}

func (c *Client) Metadata() Metadata {
	return c.metadata
}

// Path returns the filesystem path of the executable this client runs.
func (c *Client) Path() string {
	return c.path
}

// HandshakeDone reports whether the plugin protocol handshake was completed.
// call_function uses this to route automatically: handshook clients use the
// typed plugin transport (function.call), non-handshook clients send the
// method name directly as a raw JSON-RPC request.
func (c *Client) HandshakeDone() bool {
	return c.handshakeDone
}

// SetName overrides the library name used to register this client. It is only
// meaningful before a client is added to a Manager and is intended for raw
// (non-plugin-handshake) clients whose name would otherwise be empty.
func (c *Client) SetName(name string) {
	c.metadata.Name = NormalizeLibraryName(name)
	if c.metadata.Transport == "" {
		c.metadata.Transport = "json"
	}
}

// Call sends a raw JSON-RPC request to the executable and unmarshals the result
// into out (which may be nil to ignore the result). params may be any
// JSON-marshalable value (struct, map, slice, scalar). It is the low-level
// building block for non-plugin JSON-RPC peers; plugin callers should prefer
// CallFunction / NewObject / CallMethod which use the plugin method names.
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	return c.call(ctx, method, params, nil, out)
}

// Batch sends multiple raw JSON-RPC requests in one batch frame and returns
// results in the same order as requests. Batch does not support host callbacks.
func (c *Client) Batch(ctx context.Context, requests []batchRequest) ([]json.RawMessage, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	client := c.rpc
	if client == nil {
		client = c.peer.Client()
	}
	calls := make([]jsonrpc.BatchCall, len(requests))
	for i, req := range requests {
		calls[i] = jsonrpc.BatchCall{Method: req.Method, Params: req.Params}
	}
	results := client.CallBatch(ctx, calls)
	out := make([]json.RawMessage, len(results))
	for i, r := range results {
		if r.Err != nil {
			return nil, fmt.Errorf("batch call %d (%s): %w", i, requests[i].Method, mapRPCError(r.Err))
		}
		out[i] = r.Result
	}
	return out, nil
}

// Close shuts down this plugin process. The plugin.shutdown notification is
// best-effort: peers that do not implement the plugin protocol (e.g. raw
// JSON-RPC executables loaded via LoadPath(scriptling=false)) will return a
// method-not-found error which is intentionally ignored. Handshaken Scriptling
// plugins still report shutdown RPC errors. Real failures — the process not
// exiting, or exiting with a non-zero status — are also reported.
func (c *Client) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c.closing.Store(true)
	shutdownErr := c.call(ctx, "plugin.shutdown", nil, nil, nil)
	if c.rpc != nil {
		c.doneClose.Do(func() { close(c.done) })
		if shutdownErr != nil && c.HandshakeDone() {
			return shutdownErr
		}
		return nil
	}
	// stdio: closing the Peer closes the child's stdin, waits for it to exit
	// (up to the shutdown timeout), reaps it, and fires onProcessExit.
	var first error
	if shutdownErr != nil && c.HandshakeDone() {
		first = shutdownErr
	}
	if err := c.peer.Close(); err != nil && first == nil {
		first = err
	}
	c.doneClose.Do(func() { close(c.done) })
	return first
}

// Health reports whether this plugin process and stdio transport are healthy.
func (c *Client) Health() error {
	if c.rpc != nil {
		select {
		case <-c.done:
			return errors.New("plugin http client closed")
		default:
			return nil
		}
	}
	select {
	case <-c.done:
		if err := c.waitError(); err != nil {
			return err
		}
		return errors.New("plugin process exited")
	default:
		return nil
	}
}

func (c *Client) CallFunction(ctx context.Context, name string, args []Value, kwargs map[string]Value) (Value, error) {
	var result Value
	err := c.call(ctx, "function.call", functionCallParams{
		Name:   name,
		Args:   args,
		Kwargs: kwargs,
	}, nil, &result)
	return result, err
}

func (c *Client) CallFunctionWithCallbacks(ctx context.Context, name string, args []Value, kwargs map[string]Value, callbacks *callbackSet) (Value, error) {
	var result Value
	err := c.call(ctx, "function.call", functionCallParams{
		Name:   name,
		Args:   args,
		Kwargs: kwargs,
	}, callbacks, &result)
	return result, err
}

func (c *Client) NewObject(ctx context.Context, class string, args []Value, kwargs map[string]Value) (*RemoteRef, error) {
	var result RemoteRef
	err := c.call(ctx, "object.new", objectNewParams{
		Class:  class,
		Args:   args,
		Kwargs: kwargs,
	}, nil, &result)
	return &result, err
}

func (c *Client) NewObjectWithCallbacks(ctx context.Context, class string, args []Value, kwargs map[string]Value, callbacks *callbackSet) (*RemoteRef, error) {
	var result RemoteRef
	err := c.call(ctx, "object.new", objectNewParams{
		Class:  class,
		Args:   args,
		Kwargs: kwargs,
	}, callbacks, &result)
	return &result, err
}

func (c *Client) CallMethod(ctx context.Context, objectID, method string, args []Value, kwargs map[string]Value) (Value, error) {
	var result Value
	err := c.call(ctx, "object.call_method", methodCallParams{
		ObjectID: objectID,
		Method:   method,
		Args:     args,
		Kwargs:   kwargs,
	}, nil, &result)
	return result, err
}

func (c *Client) CallMethodWithCallbacks(ctx context.Context, objectID, method string, args []Value, kwargs map[string]Value, callbacks *callbackSet) (Value, error) {
	var result Value
	err := c.call(ctx, "object.call_method", methodCallParams{
		ObjectID: objectID,
		Method:   method,
		Args:     args,
		Kwargs:   kwargs,
	}, callbacks, &result)
	return result, err
}

func (c *Client) DestroyObject(ctx context.Context, objectID string) error {
	return c.call(ctx, "object.destroy", objectDestroyParams{
		ObjectID: objectID,
	}, nil, nil)
}

// call sends a plugin method call. For stdio clients it registers any host
// callbacks for the call's lifetime so inbound callback.call requests can be
// routed back to this call while it is in flight. For HTTP clients callbacks
// are rejected (the transport is not bidirectional).
func (c *Client) call(ctx context.Context, method string, params any, callbacks *callbackSet, result any) error {
	if c.rpc != nil {
		return c.httpCall(ctx, method, params, callbacks, result)
	}
	if callbacks != nil {
		owner := &callbackOwner{set: callbacks, ctx: ctx}
		c.mu.Lock()
		for callbackID := range callbacks.callbacks {
			c.callbackOwners[callbackID] = owner
		}
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			for callbackID := range callbacks.callbacks {
				delete(c.callbackOwners, callbackID)
			}
			c.mu.Unlock()
		}()
	}
	return mapRPCError(c.peer.Client().Call(ctx, method, params, result))
}

func (c *Client) httpCall(ctx context.Context, method string, params any, callbacks *callbackSet, result any) error {
	if callbacks != nil && len(callbacks.callbacks) > 0 {
		return fmt.Errorf("callbacks are not supported over http json-rpc transport")
	}
	select {
	case <-c.done:
		return fmt.Errorf("plugin http client closed")
	default:
	}
	return mapRPCError(c.rpc.Call(ctx, method, params, result))
}

// mapRPCError converts a jsonrpc error into the plugin-protocol RPCError so the
// existing error contract (message text, *RPCError type) is preserved. Other
// errors (transport, context) pass through unchanged.
func mapRPCError(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		return &RPCError{Code: rpcErr.Code, Message: rpcErr.Message}
	}
	return err
}

// newPluginPeerServer builds the inbound method registry for a stdio peer: it
// routes the plugin protocol's reverse-direction requests (callback.call and
// host.log) back to the host. The server closes over the client, so it must be
// constructed before the peer starts reading.
func newPluginPeerServer(c *Client) *jsonrpc.Server {
	srv := jsonrpc.NewServer()
	srv.Handle("callback.call", func(ctx context.Context, params json.RawMessage) (any, error) {
		var p callbackCallParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, jsonrpc.NewError(-32000, err.Error(), nil)
		}
		c.mu.Lock()
		owner := c.callbackOwners[p.ID]
		c.mu.Unlock()
		if owner == nil {
			return nil, jsonrpc.NewError(-32000, "unknown callback "+p.ID, nil)
		}
		result, err := callHostCallback(owner.ctx, owner.set, p)
		if err != nil {
			return nil, jsonrpc.NewError(-32000, err.Error(), nil)
		}
		return result, nil
	})
	srv.Handle("host.log", func(ctx context.Context, params json.RawMessage) (any, error) {
		var p logParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, jsonrpc.NewError(-32000, err.Error(), nil)
		}
		c.routeLog(p)
		return Value{Type: valueNull}, nil
	})
	return srv
}

// routeLog forwards a plugin log record to the host logger, if one is set.
func (c *Client) routeLog(params logParams) {
	log := c.getLogger()
	if log == nil {
		return
	}
	args := make([]any, 0, len(params.Args))
	for _, arg := range params.Args {
		args = append(args, transportValueToAny(arg))
	}
	switch strings.ToLower(params.Level) {
	case "trace":
		log.Trace(params.Message, args...)
	case "debug":
		log.Debug(params.Message, args...)
	case "warn", "warning":
		log.Warn(params.Message, args...)
	case "error":
		log.Error(params.Message, args...)
	case "fatal":
		log.Fatal(params.Message, args...)
	default:
		log.Info(params.Message, args...)
	}
}

func (c *Client) setLogger(log logger.Logger) {
	c.stateMu.Lock()
	c.logger = log
	c.stateMu.Unlock()
}

func (c *Client) getLogger() logger.Logger {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.logger
}

// onProcessExit is the jsonrpc WithOnExit callback: it records the subprocess
// exit status, signals done, and fires the crash handler when the process died
// on its own (not during a normal Close).
func (c *Client) onProcessExit(waitErr error) {
	c.stateMu.Lock()
	c.waitErr = waitErr
	c.stateMu.Unlock()
	c.markDone()
}

// markDone closes the done channel (idempotent) and notifies any crash handler.
func (c *Client) markDone() {
	c.doneClose.Do(func() { close(c.done) })
	c.notifyExit()
}

func (c *Client) waitError() error {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.waitErr
}

func (c *Client) setExitHandler(handler func(error)) {
	c.stateMu.Lock()
	c.exitHandler = handler
	c.stateMu.Unlock()
	// If the process already exited before the handler was installed, fire it.
	select {
	case <-c.done:
		c.notifyExit()
	default:
	}
}

// notifyExit fires the crash handler once, unless this is a normal Close
// (closing is set) or no handler is installed. A nil waitErr is reported as
// "plugin process exited".
func (c *Client) notifyExit() {
	if c.closing.Load() {
		return
	}
	c.stateMu.Lock()
	handler := c.exitHandler
	err := c.waitErr
	c.stateMu.Unlock()
	if handler == nil {
		return
	}
	if !c.exitFired.CompareAndSwap(false, true) {
		return
	}
	if err == nil {
		err = errors.New("plugin process exited")
	}
	handler(err)
}
