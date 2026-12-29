// examples/distributed_locks.go
// Demonstrates distributed locking patterns with kvlite

package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/lofoneh/kvlite/pkg/client"
)

// DistributedLock provides distributed locking functionality
type DistributedLock struct {
	client *client.Client
	key    string
	lockID string
	ttl    int // Lock TTL in seconds
}

// LockManager manages distributed locks
type LockManager struct {
	client *client.Client
}

// NewLockManager creates a new lock manager
func NewLockManager(addr string) (*LockManager, error) {
	c, err := client.NewClient(addr)
	if err != nil {
		return nil, err
	}
	return &LockManager{client: c}, nil
}

// Close closes the connection to the server
func (lm *LockManager) Close() {
	lm.client.Close()
}

// NewLock creates a new distributed lock with a unique ID
func (lm *LockManager) NewLock(name string, ttlSeconds int) *DistributedLock {
	return &DistributedLock{
		client: lm.client,
		key:    "lock:" + name,
		lockID: rand.Text(),
		ttl:    ttlSeconds,
	}
}

// holder returns the ID of the lock's current holder, or "" if there is none
func (dl *DistributedLock) holder() (string, error) {
	id, err := dl.client.Get(dl.key)
	if errors.Is(err, client.ErrNotFound) {
		return "", nil
	}
	return id, err
}

// Acquire attempts to acquire the lock
// Returns true if lock was acquired, false if held by another process
//
// This is not safe yet: checking the lock and taking it are two steps, so two
// processes that do it at the same moment can both succeed.
func (dl *DistributedLock) Acquire() (bool, error) {
	holder, err := dl.holder()
	if err != nil {
		return false, err
	}
	if holder != "" && holder != dl.lockID {
		return false, nil // Lock held by someone else
	}

	// Acquire it, or refresh the TTL if it's ours already
	_, err = dl.client.Do("SETEX", dl.key, strconv.Itoa(dl.ttl), dl.lockID)
	return err == nil, err
}

// AcquireWithRetry attempts to acquire the lock with retries
func (dl *DistributedLock) AcquireWithRetry(maxAttempts int, retryDelay time.Duration) (bool, error) {
	for i := range maxAttempts {
		acquired, err := dl.Acquire()
		if err != nil {
			return false, err
		}
		if acquired {
			return true, nil
		}
		if i < maxAttempts-1 {
			time.Sleep(retryDelay)
		}
	}
	return false, nil
}

// Release releases the lock (only if we own it)
func (dl *DistributedLock) Release() (bool, error) {
	holder, err := dl.holder()
	if err != nil || holder != dl.lockID {
		return false, err
	}
	reply, err := dl.client.Do("DEL", dl.key)
	return reply == int64(1), err
}

// Extend extends the lock TTL (only if we own it)
func (dl *DistributedLock) Extend() (bool, error) {
	holder, err := dl.holder()
	if err != nil || holder != dl.lockID {
		return false, err
	}
	reply, err := dl.client.Do("EXPIRE", dl.key, strconv.Itoa(dl.ttl))
	return reply == int64(1), err
}

// IsHeld checks if the lock is currently held (by anyone)
func (dl *DistributedLock) IsHeld() (bool, string, error) {
	holder, err := dl.holder()
	return holder != "", holder, err
}

// Semaphore implements a distributed semaphore
type Semaphore struct {
	manager  *LockManager
	name     string
	maxCount int
	ttl      int
}

// NewSemaphore creates a distributed semaphore
func (lm *LockManager) NewSemaphore(name string, maxCount int, ttlSeconds int) *Semaphore {
	return &Semaphore{
		manager:  lm,
		name:     name,
		maxCount: maxCount,
		ttl:      ttlSeconds,
	}
}

// Acquire acquires a semaphore slot
func (s *Semaphore) Acquire() (*DistributedLock, error) {
	// Try each slot until we get one
	for i := 0; i < s.maxCount; i++ {
		lock := s.manager.NewLock(fmt.Sprintf("%s:slot:%d", s.name, i), s.ttl)
		acquired, err := lock.Acquire()
		if err != nil {
			return nil, err
		}
		if acquired {
			return lock, nil
		}
	}

	return nil, fmt.Errorf("semaphore full")
}

func main() {
	fmt.Println("kvlite Distributed Locking Demo")
	fmt.Println("================================")

	lm, err := NewLockManager("localhost:6380")
	if err != nil {
		log.Fatal("Failed to connect:", err)
	}
	defer lm.Close()

	// Example 1: Basic Lock Usage
	fmt.Println("\n1. Basic Lock Acquisition")

	lock1 := lm.NewLock("resource:database", 30)
	acquired, err := lock1.Acquire()
	if err != nil {
		log.Fatal("Failed to acquire lock:", err)
	}
	fmt.Printf("   Lock acquired: %v\n", acquired)

	// Check if held
	held, holder, _ := lock1.IsHeld()
	fmt.Printf("   Lock held: %v, holder: %s...\n", held, holder[:16])

	// Release
	released, _ := lock1.Release()
	fmt.Printf("   Lock released: %v\n", released)

	// Example 2: Lock Contention
	fmt.Println("\n2. Lock Contention Demo")

	lock2a := lm.NewLock("critical:section", 10)
	lock2b := lm.NewLock("critical:section", 10)

	// First process acquires
	acquired, _ = lock2a.Acquire()
	fmt.Printf("   Process A acquired: %v\n", acquired)

	// Second process tries to acquire (should fail)
	acquired, _ = lock2b.Acquire()
	fmt.Printf("   Process B acquired: %v (expected: false)\n", acquired)

	// Release and retry
	lock2a.Release()
	acquired, _ = lock2b.Acquire()
	fmt.Printf("   Process B acquired after release: %v\n", acquired)
	lock2b.Release()

	// Example 3: Lock with Retry
	fmt.Println("\n3. Lock with Retry")

	lock3 := lm.NewLock("retry:resource", 5)

	// Acquire with retries
	acquired, _ = lock3.AcquireWithRetry(3, 100*time.Millisecond)
	fmt.Printf("   Acquired with retry: %v\n", acquired)
	lock3.Release()

	// Example 4: Lock Extension
	fmt.Println("\n4. Lock TTL Extension")

	lock4 := lm.NewLock("long:operation", 5)

	lock4.Acquire()
	fmt.Println("   Lock acquired (TTL: 5 seconds)")

	// Simulate long operation
	for i := range 3 {
		time.Sleep(2 * time.Second)
		extended, _ := lock4.Extend()
		fmt.Printf("   Extended lock at %ds: %v\n", (i+1)*2, extended)
	}
	lock4.Release()

	// Example 5: Concurrent Workers with Locks
	fmt.Println("\n5. Concurrent Workers with Locks")

	var wg sync.WaitGroup
	results := make(chan string, 5)

	for i := range 5 {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()

			lock := lm.NewLock("shared:resource", 3)

			// Try to acquire with retries
			acquired, _ := lock.AcquireWithRetry(5, 200*time.Millisecond)

			if acquired {
				results <- fmt.Sprintf("   Worker %d: acquired lock, processing...", workerID)
				time.Sleep(500 * time.Millisecond) // Simulate work
				lock.Release()
				results <- fmt.Sprintf("   Worker %d: released lock", workerID)
			} else {
				results <- fmt.Sprintf("   Worker %d: failed to acquire lock", workerID)
			}
		}(i)
	}

	// Collect results
	go func() {
		wg.Wait()
		close(results)
	}()

	for result := range results {
		fmt.Println(result)
	}

	// Example 6: Distributed Semaphore
	fmt.Println("\n6. Distributed Semaphore (max 3 concurrent)")

	semaphore := lm.NewSemaphore("api:connections", 3, 10)

	var semWg sync.WaitGroup
	for i := range 5 {
		semWg.Add(1)
		go func(workerID int) {
			defer semWg.Done()

			lock, err := semaphore.Acquire()
			if err != nil {
				fmt.Printf("   Worker %d: %v\n", workerID, err)
				return
			}
			defer lock.Release()

			fmt.Printf("   Worker %d: acquired semaphore slot\n", workerID)
			time.Sleep(1 * time.Second)
			fmt.Printf("   Worker %d: releasing slot\n", workerID)
		}(i)
	}

	semWg.Wait()

	// Example 7: Lock Best Practices
	fmt.Println("\n7. Lock Best Practices")
	fmt.Println("   - Always use TTL to prevent deadlocks")
	fmt.Println("   - Check lock ownership before release")
	fmt.Println("   - Use unique lock IDs per process")
	fmt.Println("   - Extend TTL for long operations")
	fmt.Println("   - Implement retry with backoff")

	fmt.Println("\nDistributed locking demo complete!")
}
