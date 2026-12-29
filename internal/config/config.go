// internal/config/config.go
package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds the server configuration
type Config struct {
	// Host to bind to (default: localhost)
	Host string

	// Port to listen on (default: 6380)
	Port int

	// MaxConnections limits concurrent connections (0 = unlimited)
	MaxConnections int

	// Password that clients must send before other commands (empty = none)
	Password string

	// TLSCert and TLSKey are the paths of PEM files. If they are set, the server
	// only accepts TLS connections.
	TLSCert string
	TLSKey  string

	// IdleTimeout closes connections without any traffic for this long (0 = never)
	IdleTimeout time.Duration

	// MaxMemory limits the memory of keys and values, for example "512mb"
	// (empty = unlimited). See MemoryLimit.
	MaxMemory string

	// EvictionPolicy is what happens at the limit: EvictLRU or EvictNothing
	EvictionPolicy string
}

// Eviction policies, with the names Redis uses
const (
	EvictLRU     = "allkeys-lru" // remove the least recently used keys
	EvictNothing = "noeviction"  // refuse writes that need more memory
)

// MemoryLimit returns MaxMemory in bytes, or 0 if it is unlimited
func (c *Config) MemoryLimit() (int64, error) {
	if c.MaxMemory == "" || c.MaxMemory == "0" {
		return 0, nil
	}
	number, unit := strings.ToLower(strings.TrimSpace(c.MaxMemory)), int64(1)
	for suffix, size := range map[string]int64{"kb": 1 << 10, "mb": 1 << 20, "gb": 1 << 30} {
		if n, ok := strings.CutSuffix(number, suffix); ok {
			number, unit = strings.TrimSpace(n), size
			break
		}
	}
	n, err := strconv.ParseInt(number, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64/unit {
		return 0, fmt.Errorf("invalid memory limit: %q (use for example 512mb or 2gb)", c.MaxMemory)
	}
	if n*unit < 1<<20 {
		return 0, fmt.Errorf("memory limit is too low: %q is %d bytes, but at least 1mb is needed", c.MaxMemory, n*unit)
	}
	return n * unit, nil
}

// Default returns the default configuration
func Default() *Config {
	return &Config{
		Host:           "localhost",
		Port:           6380,
		MaxConnections: 0,
	}
}

// LoadFromEnv loads configuration from environment variables
func LoadFromEnv() *Config {
	cfg := Default()

	if host := os.Getenv("KVLITE_HOST"); host != "" {
		cfg.Host = host
	}

	if port := os.Getenv("KVLITE_PORT"); port != "" {
		if p, err := strconv.Atoi(port); err == nil {
			cfg.Port = p
		}
	}

	if maxConn := os.Getenv("KVLITE_MAX_CONNECTIONS"); maxConn != "" {
		if m, err := strconv.Atoi(maxConn); err == nil {
			cfg.MaxConnections = m
		}
	}

	cfg.Password = os.Getenv("KVLITE_PASSWORD")
	cfg.TLSCert = os.Getenv("KVLITE_TLS_CERT")
	cfg.TLSKey = os.Getenv("KVLITE_TLS_KEY")
	cfg.MaxMemory = os.Getenv("KVLITE_MAX_MEMORY")
	if policy := os.Getenv("KVLITE_EVICTION_POLICY"); policy != "" {
		cfg.EvictionPolicy = policy
	}

	return cfg
}

// Address returns the full address string (host:port)
func (c *Config) Address() string {
	return net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
}

// Validate checks if the configuration is valid
func (c *Config) Validate() error {
	// Port 0 is allowed for OS-assigned random port
	if c.Port < 0 || c.Port > 65535 {
		return fmt.Errorf("invalid port: %d (must be 0-65535)", c.Port)
	}
	if c.MaxConnections < 0 {
		return fmt.Errorf("invalid max connections: %d (must be >= 0)", c.MaxConnections)
	}
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return errors.New("TLS needs both a certificate and a key")
	}
	if c.IdleTimeout < 0 {
		return fmt.Errorf("invalid idle timeout: %v (must be >= 0)", c.IdleTimeout)
	}
	if _, err := c.MemoryLimit(); err != nil {
		return err
	}
	switch c.EvictionPolicy {
	case "", EvictLRU, EvictNothing:
	default:
		return fmt.Errorf("invalid eviction policy: %q (use %s or %s)", c.EvictionPolicy, EvictLRU, EvictNothing)
	}
	return nil
}
