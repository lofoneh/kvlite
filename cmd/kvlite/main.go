// cmd/kvlite/main.go
package main

import (
	"cmp"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/lofoneh/kvlite/internal/config"
	"github.com/lofoneh/kvlite/internal/engine"
	"github.com/lofoneh/kvlite/internal/version"
	"github.com/lofoneh/kvlite/pkg/api"
)

var (
	host             = flag.String("host", "", "Host to bind to (default: localhost)")
	port             = flag.Int("port", 0, "Port to listen on (default: 6380)")
	maxConnections   = flag.Int("max-connections", 0, "Maximum concurrent connections (0 = unlimited)")
	passwordFile     = flag.String("password-file", "", "File with the password clients must send (or set KVLITE_PASSWORD)")
	tlsCert          = flag.String("tls-cert", "", "Certificate file (PEM). Only accepts TLS connections if set.")
	tlsKey           = flag.String("tls-key", "", "Private key file (PEM) for --tls-cert")
	idleTimeout      = flag.Duration("idle-timeout", 0, "Close connections without traffic for this long (0 = never)")
	maxMemory        = flag.String("max-memory", "", "Memory limit for keys and values, for example 512mb (default: unlimited)")
	evictionPolicy   = flag.String("eviction-policy", "", "At the memory limit: allkeys-lru removes the least recently used keys (default), noeviction refuses writes")
	walPath          = flag.String("wal-path", "./data", "Path for WAL files")
	syncMode         = flag.Bool("sync-mode", false, "Sync to disk after every write (slower but safer)")
	maxWALEntries    = flag.Int64("max-wal-entries", 10000, "Trigger compaction after this many entries")
	maxWALSize       = flag.Int64("max-wal-size", 10*1024*1024, "Trigger compaction after this size (bytes)")
	compactInterval  = flag.Duration("compact-interval", 1*time.Minute, "How often to check for compaction")
	ttlCheckInterval = flag.Duration("ttl-check-interval", 1*time.Second, "How often to check for expired keys")
	enableAnalytics  = flag.Bool("enable-analytics", true, "Enable AI-powered analytics and smart scheduling")
	showVersion      = flag.Bool("version", false, "Print version and exit")
)

const appName = "kvlite"

func main() {
	flag.Parse()

	if *showVersion {
		fmt.Printf("%s version %s\n", appName, version.Version)
		os.Exit(0)
	}

	// Load configuration
	cfg := config.LoadFromEnv()

	// Override with command-line flags
	if *host != "" {
		cfg.Host = *host
	}
	if *port != 0 {
		cfg.Port = *port
	}
	if *maxConnections != 0 {
		cfg.MaxConnections = *maxConnections
	}
	if *passwordFile != "" {
		password, err := os.ReadFile(*passwordFile)
		if err != nil {
			log.Fatalf("Configuration error: %v", err)
		}
		if cfg.Password = strings.TrimRight(string(password), "\r\n"); cfg.Password == "" {
			log.Fatalf("Configuration error: %s is empty", *passwordFile)
		}
	}
	if *tlsCert != "" || *tlsKey != "" {
		cfg.TLSCert, cfg.TLSKey = *tlsCert, *tlsKey
	}
	cfg.IdleTimeout = *idleTimeout
	if *maxMemory != "" {
		cfg.MaxMemory = *maxMemory
	}
	if *evictionPolicy != "" {
		cfg.EvictionPolicy = *evictionPolicy
	}

	// Validate configuration
	if err := cfg.Validate(); err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	// Print startup banner
	printBanner(cfg)

	// Initialize engine with persistence
	log.Printf("Initializing engine (WAL path: %s, sync mode: %v, analytics: %v)...", *walPath, *syncMode, *enableAnalytics)
	memoryLimit, _ := cfg.MemoryLimit() // checked by Validate
	limitProcessMemory(memoryLimit)
	eng, err := engine.New(engine.Options{
		WALPath:            *walPath,
		SyncMode:           *syncMode,
		MaxWALEntries:      *maxWALEntries,
		MaxWALSize:         *maxWALSize,
		CompactionInterval: *compactInterval,
		TTLCheckInterval:   *ttlCheckInterval,
		EnableAnalytics:    *enableAnalytics,
		MaxMemory:          memoryLimit,
		NoEviction:         cfg.EvictionPolicy == config.EvictNothing,
	})
	if err != nil {
		log.Fatalf("Failed to create engine: %v", err)
	}
	defer eng.Close()

	log.Printf("Engine initialized with %d keys", eng.Len())

	// Create and start server
	server := api.NewServer(cfg, eng)

	// Handle graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	errChan := make(chan error, 1)
	go func() {
		errChan <- server.Start()
	}()

	// Wait for shutdown signal or error
	select {
	case sig := <-sigChan:
		log.Printf("Received signal: %v, shutting down...", sig)
		if err := server.Shutdown(); err != nil {
			log.Printf("Error during shutdown: %v", err)
			os.Exit(1)
		}
	case err := <-errChan:
		if err != nil {
			log.Fatalf("Server error: %v", err)
		}
	}

	log.Println("kvlite stopped")
}

// limitProcessMemory makes Go collect garbage earlier if there is a limit for keys
// and values. By default, garbage can grow until it is as large as the data. With
// less room than this, writes get much slower when the sizes of values change,
// because Go can't use the gaps that small values leave for larger ones.
func limitProcessMemory(limit int64) {
	if limit > 0 && os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(limit + limit/2 + 64<<20)
	}
}

func printBanner(cfg *config.Config) {
	banner := `
╔═══════════════════════════════════════╗
║           kvlite v%s                ║
║   Fast In-Memory Key-Value Store      ║
╚═══════════════════════════════════════╝
`
	fmt.Printf(banner, version.Version)
	fmt.Printf("Configuration:\n")
	fmt.Printf("  Address:         %s\n", cfg.Address())
	fmt.Printf("  Max Connections: ")
	if cfg.MaxConnections == 0 {
		fmt.Println("unlimited")
	} else {
		fmt.Printf("%d\n", cfg.MaxConnections)
	}
	fmt.Printf("  Memory Limit:    ")
	if limit, _ := cfg.MemoryLimit(); limit == 0 {
		fmt.Println("unlimited")
	} else {
		fmt.Printf("%d bytes (%s)\n", limit, cmp.Or(cfg.EvictionPolicy, config.EvictLRU))
	}
	fmt.Println()
}
