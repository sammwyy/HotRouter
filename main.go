package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fatih/color"
	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
)

// RouteConfig represents a single route configuration
type RouteConfig struct {
	Host       string    `json:"host"`
	Target     string    `json:"target"`
	LastAccess time.Time `json:"last_access"`
}

// Router manages all route configurations
type Router struct {
	routes    map[string]*RouteConfig
	mu        sync.RWMutex
	secret    string
	debug     bool
	autoclean time.Duration
	upgrader  websocket.Upgrader
}

// NewRouter creates a new router instance
func NewRouter(secret string, debug bool, autoclean time.Duration) *Router {
	return &Router{
		routes:    make(map[string]*RouteConfig),
		secret:    secret,
		debug:     debug,
		autoclean: autoclean,
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool {
				return true // Allow all origins for simplicity
			},
		},
	}
}

// AddRoute adds or updates a route configuration
func (r *Router) AddRoute(host, target string) error {
	// Validate target URL
	_, err := url.Parse(target)
	if err != nil {
		return fmt.Errorf("invalid target URL: %v", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.routes[host] = &RouteConfig{
		Host:       host,
		Target:     target,
		LastAccess: time.Now(),
	}

	if r.debug {
		if strings.Contains(host, "*") {
			color.Green("✓ Wildcard route added: %s -> %s", host, target)
		} else {
			color.Green("✓ Route added: %s -> %s", host, target)
		}
	}
	return nil
}

// GetRoute retrieves a route configuration with wildcard support
func (r *Router) GetRoute(host string) (*RouteConfig, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// First try exact match
	if route, exists := r.routes[host]; exists {
		route.LastAccess = time.Now()
		return route, true
	}

	// Try wildcard matching
	if route := r.findWildcardMatch(host); route != nil {
		route.LastAccess = time.Now()
		return route, true
	}

	return nil, false
}

// findWildcardMatch finds a matching wildcard pattern for the given host
func (r *Router) findWildcardMatch(host string) *RouteConfig {
	// Try all possible wildcard combinations
	for pattern := range r.routes {
		if strings.Contains(pattern, "*") && r.matchesWildcardPattern(host, pattern) {
			return r.routes[pattern]
		}
	}

	return nil
}

// matchesWildcardPattern checks if a host matches a wildcard pattern
func (r *Router) matchesWildcardPattern(host, pattern string) bool {
	hostParts := strings.Split(host, ".")
	patternParts := strings.Split(pattern, ".")

	// If different number of parts and no ** wildcard, no match
	if len(hostParts) != len(patternParts) && !strings.Contains(pattern, "**") {
		return false
	}

	return r.matchParts(hostParts, patternParts, 0, 0)
}

// matchParts recursively matches host parts against pattern parts
func (r *Router) matchParts(hostParts, patternParts []string, hostIdx, patternIdx int) bool {
	// If we've consumed all pattern parts
	if patternIdx >= len(patternParts) {
		return hostIdx >= len(hostParts)
	}

	// If we've consumed all host parts but still have pattern parts
	if hostIdx >= len(hostParts) {
		// Check if remaining pattern parts are all wildcards
		for i := patternIdx; i < len(patternParts); i++ {
			if patternParts[i] != "*" && patternParts[i] != "**" {
				return false
			}
		}
		return true
	}

	currentPattern := patternParts[patternIdx]

	switch currentPattern {
	case "*":
		// Single wildcard matches exactly one part
		return r.matchParts(hostParts, patternParts, hostIdx+1, patternIdx+1)

	case "**":
		// Double wildcard matches zero or more parts
		// Try matching with consuming 0, 1, 2, ... host parts
		for i := 0; i <= len(hostParts)-hostIdx; i++ {
			if r.matchParts(hostParts, patternParts, hostIdx+i, patternIdx+1) {
				return true
			}
		}
		return false

	default:
		// Literal match required
		if hostParts[hostIdx] == currentPattern {
			return r.matchParts(hostParts, patternParts, hostIdx+1, patternIdx+1)
		}
		return false
	}
}

// GetAllRoutes returns all route configurations
func (r *Router) GetAllRoutes() map[string]*RouteConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()

	routes := make(map[string]*RouteConfig)
	for k, v := range r.routes {
		routes[k] = v
	}
	return routes
}

// DeleteRoute removes a route configuration
func (r *Router) DeleteRoute(host string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.routes[host]; exists {
		delete(r.routes, host)
		if r.debug {
			color.Yellow("⚠ Route deleted: %s", host)
		}
		return true
	}
	return false
}

// CleanupStaleRoutes removes routes that haven't been accessed recently
func (r *Router) CleanupStaleRoutes() {
	if r.autoclean <= 0 {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	for host, route := range r.routes {
		if now.Sub(route.LastAccess) > r.autoclean {
			delete(r.routes, host)
			if r.debug {
				color.Red("🗑 Auto-cleaned stale route: %s (last access: %s)", host, route.LastAccess.Format(time.RFC3339))
			}
		}
	}
}

// StartCleanupTimer starts the automatic cleanup timer
func (r *Router) StartCleanupTimer(ctx context.Context) {
	if r.autoclean <= 0 {
		return
	}

	ticker := time.NewTicker(r.autoclean / 2) // Check twice as often as the cleanup interval
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.CleanupStaleRoutes()
			}
		}
	}()
}

// ProxyHandler handles HTTP and WebSocket requests
func (r *Router) ProxyHandler(w http.ResponseWriter, req *http.Request) {
	host := req.Host
	if strings.Contains(host, ":") {
		host = strings.Split(host, ":")[0]
	}

	route, exists := r.GetRoute(host)
	if !exists {
		if r.debug {
			color.Red("❌ No route found for host: %s (tried exact and wildcard matching)", host)
		}
		http.Error(w, "No route configured for this host", http.StatusNotFound)
		return
	}

	// Log which pattern was matched
	if r.debug {
		if route.Host != host {
			color.Cyan("🔄 Proxying HTTP %s %s -> %s (matched pattern: %s)", req.Method, host, route.Target, route.Host)
		} else {
			color.Cyan("🔄 Proxying HTTP %s %s -> %s", req.Method, host, route.Target)
		}
	}

	targetURL, err := url.Parse(route.Target)
	if err != nil {
		if r.debug {
			color.Red("❌ Invalid target URL for host %s: %v", host, err)
		}
		http.Error(w, "Invalid target configuration", http.StatusInternalServerError)
		return
	}

	// Check if it's a WebSocket upgrade request
	if websocket.IsWebSocketUpgrade(req) {
		r.handleWebSocket(w, req, targetURL)
		return
	}

	// Handle regular HTTP request
	proxy := httputil.NewSingleHostReverseProxy(targetURL)
	proxy.Director = func(req *http.Request) {
		req.URL.Scheme = targetURL.Scheme
		req.URL.Host = targetURL.Host
		req.Host = targetURL.Host
	}

	proxy.ServeHTTP(w, req)
}

// handleWebSocket proxies WebSocket connections
func (r *Router) handleWebSocket(w http.ResponseWriter, req *http.Request, targetURL *url.URL) {
	// Connect to the target WebSocket server
	wsURL := *targetURL
	if wsURL.Scheme == "http" {
		wsURL.Scheme = "ws"
	} else if wsURL.Scheme == "https" {
		wsURL.Scheme = "wss"
	}
	wsURL.Path = req.URL.Path
	wsURL.RawQuery = req.URL.RawQuery

	if r.debug {
		color.Magenta("🔌 Proxying WebSocket %s -> %s", req.Host, wsURL.String())
	}

	// Upgrade the client connection
	clientConn, err := r.upgrader.Upgrade(w, req, nil)
	if err != nil {
		if r.debug {
			color.Red("❌ Failed to upgrade client connection: %v", err)
		}
		return
	}
	defer clientConn.Close()

	// Connect to the target server
	targetConn, _, err := websocket.DefaultDialer.Dial(wsURL.String(), nil)
	if err != nil {
		if r.debug {
			color.Red("❌ Failed to connect to target WebSocket: %v", err)
		}
		return
	}
	defer targetConn.Close()

	// Proxy messages between client and target
	done := make(chan struct{})

	// Client -> Target
	go func() {
		defer close(done)
		for {
			messageType, message, err := clientConn.ReadMessage()
			if err != nil {
				return
			}
			if err := targetConn.WriteMessage(messageType, message); err != nil {
				return
			}
		}
	}()

	// Target -> Client
	go func() {
		defer close(done)
		for {
			messageType, message, err := targetConn.ReadMessage()
			if err != nil {
				return
			}
			if err := clientConn.WriteMessage(messageType, message); err != nil {
				return
			}
		}
	}()

	<-done
}

// Dashboard API handlers
func (r *Router) authenticate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		auth := req.Header.Get("Authorization")
		if auth != "Bearer "+r.secret {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, req)
	}
}

func (r *Router) addRouteHandler(w http.ResponseWriter, req *http.Request) {
	var config struct {
		Host   string `json:"host"`
		Target string `json:"target"`
	}

	if err := json.NewDecoder(req.Body).Decode(&config); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	if config.Host == "" || config.Target == "" {
		http.Error(w, "Host and target are required", http.StatusBadRequest)
		return
	}

	// Validate wildcard patterns
	if strings.Contains(config.Host, "*") {
		if err := r.validateWildcardPattern(config.Host); err != nil {
			http.Error(w, fmt.Sprintf("Invalid wildcard pattern: %v", err), http.StatusBadRequest)
			return
		}
	}

	if err := r.AddRoute(config.Host, config.Target); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "success", "message": "Route added"})
}

// validateWildcardPattern validates wildcard pattern syntax
func (r *Router) validateWildcardPattern(pattern string) error {
	parts := strings.Split(pattern, ".")

	for i, part := range parts {
		if part == "" && i != 0 && i != len(parts)-1 {
			return fmt.Errorf("empty part in pattern")
		}
		if part != "*" && part != "**" && strings.Contains(part, "*") {
			return fmt.Errorf("invalid wildcard usage in part '%s', use '*' for single part or '**' for multiple parts", part)
		}
	}

	return nil
}

func (r *Router) getRoutesHandler(w http.ResponseWriter, req *http.Request) {
	host := req.URL.Query().Get("host")

	w.Header().Set("Content-Type", "application/json")

	if host != "" {
		if route, exists := r.GetRoute(host); exists {
			json.NewEncoder(w).Encode(route)
		} else {
			http.Error(w, "Route not found", http.StatusNotFound)
		}
		return
	}

	routes := r.GetAllRoutes()
	json.NewEncoder(w).Encode(routes)
}

func (r *Router) deleteRouteHandler(w http.ResponseWriter, req *http.Request) {
	host := req.URL.Query().Get("host")
	if host == "" {
		http.Error(w, "Host parameter is required", http.StatusBadRequest)
		return
	}

	if r.DeleteRoute(host) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "success", "message": "Route deleted"})
	} else {
		http.Error(w, "Route not found", http.StatusNotFound)
	}
}

func main() {
	var (
		port      int
		dashPort  int
		secret    string
		debug     bool
		autoclean time.Duration
	)

	rootCmd := &cobra.Command{
		Use:   "hotrouter",
		Short: "Dynamic HTTP reverse proxy with WebSocket support",
		Long:  "HotRouter is a dynamic reverse proxy that supports HTTP and WebSocket traffic with runtime configuration management.",
		Run: func(cmd *cobra.Command, args []string) {
			// Create router instance
			router := NewRouter(secret, debug, autoclean)

			// Create context for graceful shutdown
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Start cleanup timer
			router.StartCleanupTimer(ctx)

			// Setup main proxy server
			mainMux := http.NewServeMux()
			mainMux.HandleFunc("/", router.ProxyHandler)

			mainServer := &http.Server{
				Addr:    fmt.Sprintf(":%d", port),
				Handler: mainMux,
			}

			// Setup dashboard API server
			dashMux := http.NewServeMux()
			dashMux.HandleFunc("/routes", func(w http.ResponseWriter, req *http.Request) {
				switch req.Method {
				case "POST":
					router.authenticate(router.addRouteHandler)(w, req)
				case "GET":
					router.authenticate(router.getRoutesHandler)(w, req)
				case "DELETE":
					router.authenticate(router.deleteRouteHandler)(w, req)
				default:
					http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				}
			})

			dashServer := &http.Server{
				Addr:    fmt.Sprintf(":%d", dashPort),
				Handler: dashMux,
			}

			// Start servers
			go func() {
				color.Green("🚀 Starting HotRouter proxy server on port %d", port)
				if err := mainServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
					log.Fatalf("Main server failed: %v", err)
				}
			}()

			go func() {
				color.Blue("📊 Starting dashboard API on port %d", dashPort)
				if err := dashServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
					log.Fatalf("Dashboard server failed: %v", err)
				}
			}()

			if debug {
				color.Cyan("🔧 Debug mode enabled")
				if autoclean > 0 {
					color.Cyan("🧹 Auto-cleanup enabled: %v", autoclean)
				}
			}

			// Wait for interrupt signal
			c := make(chan os.Signal, 1)
			signal.Notify(c, os.Interrupt, syscall.SIGTERM)
			<-c

			color.Yellow("🛑 Shutting down servers...")

			// Graceful shutdown
			ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			if err := mainServer.Shutdown(ctx); err != nil {
				color.Red("❌ Main server shutdown error: %v", err)
			}

			if err := dashServer.Shutdown(ctx); err != nil {
				color.Red("❌ Dashboard server shutdown error: %v", err)
			}

			color.Green("✅ HotRouter stopped gracefully")
		},
	}

	rootCmd.Flags().IntVarP(&port, "port", "p", 80, "Port for the proxy server")
	rootCmd.Flags().IntVarP(&dashPort, "dashport", "d", 8080, "Port for the dashboard API")
	rootCmd.Flags().StringVarP(&secret, "secret", "s", "", "Secret token for API authentication (required)")
	rootCmd.Flags().BoolVar(&debug, "debug", false, "Enable debug logging")
	rootCmd.Flags().DurationVar(&autoclean, "autoclean", time.Hour, "Auto-clean inactive routes after this duration (0 to disable)")

	rootCmd.MarkFlagRequired("secret")

	if err := rootCmd.Execute(); err != nil {
		log.Fatal(err)
	}
}
