// scripts/test_client.go
// Simple test client for kvlite. redis-cli works too: redis-cli -p 6380
package main

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/lofoneh/kvlite/pkg/client"
)

func main() {
	addr := "localhost:6380"
	if len(os.Args) > 1 {
		addr = os.Args[1]
	}

	fmt.Printf("Connecting to kvlite at %s...\n", addr)
	c, err := client.NewClient(addr)
	if err != nil {
		log.Fatalf("Failed to connect: %v", err)
	}
	defer c.Close()

	fmt.Println("\nRunning test commands:")
	fmt.Println("=====================")
	for _, line := range []string{
		"PING",
		"SET user:1 Alice",
		"SET user:2 Bob",
		"GET user:1",
		"MGET user:1 user:2 user:999",
		"EXISTS user:1",
		"EXISTS user:999",
		"DEL user:2",
		"GET user:2",
		"INFO server",
	} {
		fmt.Printf("> %s\n", line)
		run(c, line)
	}

	fmt.Println("\nEntering interactive mode. Type 'exit' to quit.")
	scanner := bufio.NewScanner(os.Stdin)
	for fmt.Print("> "); scanner.Scan(); fmt.Print("> ") {
		line := strings.TrimSpace(scanner.Text())
		if line == "exit" {
			return
		}
		if line != "" {
			run(c, line)
		}
	}
}

// run sends a command, whose arguments are separated by spaces, and prints the
// reply.
func run(c *client.Client, line string) {
	words := strings.Fields(line)
	reply, err := c.Do(words[0], words[1:]...)
	if err != nil {
		fmt.Printf("< (error) %v\n", err)
		return
	}
	printReply("< ", reply)
}

func printReply(prefix string, reply any) {
	switch reply := reply.(type) {
	case nil:
		fmt.Println(prefix + "(nil)")
	case []any:
		if len(reply) == 0 {
			fmt.Println(prefix + "(empty list)")
		}
		for i, item := range reply {
			printReply(fmt.Sprintf("%s%d) ", prefix, i+1), item)
		}
	default:
		fmt.Printf("%s%v\n", prefix, reply)
	}
}
