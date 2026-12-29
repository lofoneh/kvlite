// examples/rate_limiting.go
// Demonstrates rate limiting patterns with kvlite

package main

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/lofoneh/kvlite/pkg/client"
)

// RateLimiter implements various rate limiting strategies
type RateLimiter struct {
	client *client.Client
}

// NewRateLimiter creates a new rate limiter
func NewRateLimiter(addr string) (*RateLimiter, error) {
	c, err := client.NewClient(addr)
	if err != nil {
		return nil, err
	}
	return &RateLimiter{client: c}, nil
}

// Close closes the connection
func (rl *RateLimiter) Close() {
	rl.client.Close()
}

// increment adds 1 to a counter that is deleted ttlSeconds after its first use
func (rl *RateLimiter) increment(key string, ttlSeconds int) (int, error) {
	reply, err := rl.client.Do("INCR", key)
	if err != nil {
		return 0, err
	}
	count := int(reply.(int64))
	if count == 1 {
		_, err = rl.client.Do("EXPIRE", key, strconv.Itoa(ttlSeconds))
	}
	return count, err
}

// loadBucket returns the level of a bucket and when it was saved, or found =
// false if there is none.
func (rl *RateLimiter) loadBucket(key string) (level float64, savedAt int64, found bool, err error) {
	value, err := rl.client.Get(key)
	if errors.Is(err, client.ErrNotFound) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	_, err = fmt.Sscan(value, &level, &savedAt)
	return level, savedAt, err == nil, err
}

// saveBucket stores a bucket, which is deleted if it isn't used for an hour.
//
// Two requests at the same moment can read the same level, and then count as
// one. Use a fixed window if the limit must be exact.
func (rl *RateLimiter) saveBucket(key string, level float64, now int64) error {
	_, err := rl.client.Do("SETEX", key, "3600", fmt.Sprintf("%.2f %d", level, now))
	return err
}

// FixedWindowLimit implements fixed window rate limiting
// Example: 100 requests per minute
func (rl *RateLimiter) FixedWindowLimit(identifier string, limit int, windowSeconds int) (bool, int, error) {
	// Create key based on current window
	window := time.Now().Unix() / int64(windowSeconds)
	key := fmt.Sprintf("ratelimit:fixed:%s:%d", identifier, window)

	count, err := rl.increment(key, windowSeconds)
	if err != nil {
		return false, 0, err
	}
	allowed := count <= limit
	remaining := max(limit-count, 0)

	return allowed, remaining, nil
}

// TokenBucketLimit implements token bucket rate limiting
// Allows burst traffic while maintaining average rate
func (rl *RateLimiter) TokenBucketLimit(identifier string, bucketSize int, refillRate float64) (bool, int, error) {
	key := fmt.Sprintf("ratelimit:bucket:%s", identifier)
	now := time.Now().Unix()

	tokens, lastRefill, found, err := rl.loadBucket(key)
	if err != nil {
		return false, 0, err
	}
	if !found { // First request - full bucket
		tokens, lastRefill = float64(bucketSize), now
	}
	// Calculate tokens to add based on time elapsed
	elapsed := float64(now - lastRefill)
	tokensToAdd := elapsed * refillRate
	tokens = tokens + tokensToAdd

	// Cap at bucket size
	if tokens > float64(bucketSize) {
		tokens = float64(bucketSize)
	}

	// Check if we have a token to consume
	allowed := tokens >= 1.0

	if allowed {
		tokens -= 1.0
	}

	if err := rl.saveBucket(key, tokens, now); err != nil {
		return false, 0, err
	}
	return allowed, int(tokens), nil
}

// LeakyBucketLimit implements leaky bucket rate limiting
// Smooths out bursty traffic
func (rl *RateLimiter) LeakyBucketLimit(identifier string, bucketSize int, leakRate float64) (bool, int, error) {
	key := fmt.Sprintf("ratelimit:leaky:%s", identifier)
	now := time.Now().Unix()

	level, lastLeak, found, err := rl.loadBucket(key)
	if err != nil {
		return false, 0, err
	}
	if !found {
		lastLeak = now
	}
	// Calculate water that leaked out
	elapsed := float64(now - lastLeak)
	leaked := elapsed * leakRate
	level = level - leaked

	if level < 0 {
		level = 0
	}

	// Check if bucket has room for another request
	allowed := level < float64(bucketSize)

	if allowed {
		level += 1.0
	}

	if err := rl.saveBucket(key, level, now); err != nil {
		return false, 0, err
	}
	return allowed, bucketSize - int(level), nil
}

func main() {
	fmt.Println("kvlite Rate Limiting Demo")
	fmt.Println("=========================")

	// Connect to kvlite server
	rl, err := NewRateLimiter("localhost:6380")
	if err != nil {
		log.Fatal("Failed to connect:", err)
	}
	defer rl.Close()

	// Example 1: Fixed Window Rate Limiting
	fmt.Println("\n1. Fixed Window Rate Limiting")
	fmt.Println("   100 requests per 60 seconds")

	for i := 1; i <= 5; i++ {
		allowed, remaining, _ := rl.FixedWindowLimit("user:123", 100, 60)
		fmt.Printf("   Request %d: allowed=%v, remaining=%d\n", i, allowed, remaining)
	}

	// Example 2: Token Bucket Rate Limiting
	fmt.Println("\n2. Token Bucket Rate Limiting")
	fmt.Println("   Bucket size: 10, Refill rate: 1 token/second")
	fmt.Println("   Allows bursts up to bucket size")

	for i := 1; i <= 12; i++ {
		allowed, tokens, _ := rl.TokenBucketLimit("api:client:456", 10, 1.0)
		status := "ALLOWED"
		if !allowed {
			status = "DENIED"
		}
		fmt.Printf("   Request %d: %s (tokens remaining: %d)\n", i, status, tokens)
	}

	// Wait for tokens to refill
	fmt.Println("   Waiting 3 seconds for token refill...")
	time.Sleep(3 * time.Second)

	for i := 1; i <= 3; i++ {
		allowed, tokens, _ := rl.TokenBucketLimit("api:client:456", 10, 1.0)
		status := "ALLOWED"
		if !allowed {
			status = "DENIED"
		}
		fmt.Printf("   Request %d: %s (tokens remaining: %d)\n", i, status, tokens)
	}

	// Example 3: Leaky Bucket Rate Limiting
	fmt.Println("\n3. Leaky Bucket Rate Limiting")
	fmt.Println("   Bucket size: 5, Leak rate: 1/second")
	fmt.Println("   Smooths bursty traffic")

	for i := 1; i <= 7; i++ {
		allowed, remaining, _ := rl.LeakyBucketLimit("endpoint:/api/data", 5, 1.0)
		status := "ALLOWED"
		if !allowed {
			status = "DENIED"
		}
		fmt.Printf("   Request %d: %s (remaining capacity: %d)\n", i, status, remaining)
	}

	// Example 4: Per-IP Rate Limiting
	fmt.Println("\n4. Per-IP Address Rate Limiting")
	ips := []string{"192.168.1.1", "192.168.1.2", "192.168.1.1"}

	for i, ip := range ips {
		allowed, remaining, _ := rl.FixedWindowLimit(fmt.Sprintf("ip:%s", ip), 100, 60)
		fmt.Printf("   Request %d from %s: allowed=%v, remaining=%d\n",
			i+1, ip, allowed, remaining)
	}

	// Example 5: Tiered Rate Limiting
	fmt.Println("\n5. Tiered Rate Limiting (by user tier)")
	tiers := map[string]int{
		"free":       10,
		"basic":      100,
		"premium":    1000,
		"enterprise": 10000,
	}

	for tier, limit := range tiers {
		allowed, remaining, _ := rl.FixedWindowLimit(
			fmt.Sprintf("tier:%s:user:789", tier),
			limit,
			60,
		)
		fmt.Printf("   %s tier (limit=%d): allowed=%v, remaining=%d\n",
			tier, limit, allowed, remaining)
	}

	// Example 6: API Endpoint Rate Limiting
	fmt.Println("\n6. Per-Endpoint Rate Limiting")
	endpoints := map[string]int{
		"/api/search": 10,   // Expensive operation
		"/api/users":  100,  // Normal operation
		"/api/health": 1000, // Health check
	}

	for endpoint, limit := range endpoints {
		allowed, remaining, _ := rl.FixedWindowLimit(
			fmt.Sprintf("endpoint:%s", endpoint),
			limit,
			60,
		)
		fmt.Printf("   %s (limit=%d/min): allowed=%v, remaining=%d\n",
			endpoint, limit, allowed, remaining)
	}

	fmt.Println("\nRate limiting demo complete!")
	fmt.Println("\nKey patterns used:")
	fmt.Println("  - ratelimit:fixed:{identifier}:{window}")
	fmt.Println("  - ratelimit:bucket:{identifier}")
	fmt.Println("  - ratelimit:leaky:{identifier}")
}
