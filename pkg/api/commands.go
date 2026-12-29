// pkg/api/commands.go
package api

import (
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/lofoneh/kvlite/internal/resp"
	"github.com/lofoneh/kvlite/internal/version"
)

const (
	errSyntax       resp.Error = "ERR syntax error"
	errNotInteger   resp.Error = "ERR value is not an integer or out of range"
	errNoAnalytics  resp.Error = "ERR analytics is not enabled"
	errTooManyConns resp.Error = "ERR max number of clients reached"
)

// redisVersion is reported to clients that decide by version which commands
// they can use. HELLO was added in Redis 6.0.
const redisVersion = "6.0.0"

// maxTTLSeconds is the longest TTL accepted (100 years). It keeps the absolute
// expiration, stored as Unix nanoseconds in an int64, from overflowing.
const maxTTLSeconds = 100 * 365 * 24 * 60 * 60

// noLimit is used as maxArgs for commands with any number of arguments
const noLimit = resp.MaxArgs

// command describes how to run a command. The arguments passed to run, and
// counted by minArgs and maxArgs, don't include the command's name.
type command struct {
	minArgs, maxArgs int
	run              func(s *Server, c *session, args []string)
}

// commands by lower-case name
var commands map[string]command

func init() { // not in the declaration, because some commands refer to the map
	commands = map[string]command{
		// Strings
		"get":    {1, 1, (*Server).get},
		"set":    {2, noLimit, (*Server).set},
		"setex":  {3, 3, (*Server).setEx},
		"append": {2, 2, (*Server).appendTo},
		"strlen": {1, 1, (*Server).strlen},
		"mget":   {1, noLimit, (*Server).mget},
		"mset":   {2, noLimit, (*Server).mset},
		"incr":   {1, 1, func(s *Server, c *session, args []string) { c.number(s.engine.IncrBy(args[0], 1)) }},
		"decr":   {1, 1, func(s *Server, c *session, args []string) { c.number(s.engine.IncrBy(args[0], -1)) }},
		"incrby": {2, 2, func(s *Server, c *session, args []string) { s.incrBy(c, args, 1) }},
		"decrby": {2, 2, func(s *Server, c *session, args []string) { s.incrBy(c, args, -1) }},

		// Keys
		"del":     {1, noLimit, (*Server).del},
		"unlink":  {1, noLimit, (*Server).del},
		"delete":  {1, noLimit, (*Server).del},
		"mdel":    {1, noLimit, (*Server).del},
		"exists":  {1, noLimit, (*Server).exists},
		"type":    {1, 1, (*Server).typeOf},
		"expire":  {2, 2, (*Server).expire},
		"ttl":     {1, 1, (*Server).ttl},
		"persist": {1, 1, (*Server).persist},
		"keys":    {1, 1, (*Server).keys},
		"scan":    {1, noLimit, (*Server).scan},
		"dbsize":  {0, 0, func(s *Server, c *session, _ []string) { c.w.Int(int64(s.engine.Len())) }},

		// Connection
		"ping":    {0, 1, (*Server).ping},
		"echo":    {1, 1, func(_ *Server, c *session, args []string) { c.w.Bulk(args[0]) }},
		"quit":    {0, 0, (*Server).quit},
		"hello":   {0, noLimit, (*Server).hello},
		"client":  {1, noLimit, (*Server).client},
		"select":  {1, 1, (*Server).selectDB},
		"command": {0, noLimit, (*Server).command},

		// Server. There is no "sync", because redis-cli takes it for the Redis
		// command that starts replication, and waits for data.
		"info":     {0, noLimit, (*Server).info},
		"config":   {1, noLimit, (*Server).config},
		"clear":    {0, 0, (*Server).clear},
		"flushdb":  {0, 1, (*Server).clear},
		"flushall": {0, 1, (*Server).clear},
		"fsync":    {0, 0, func(s *Server, c *session, _ []string) { c.status(s.engine.Sync()) }},
		"compact":  {0, 0, func(s *Server, c *session, _ []string) { c.status(s.engine.ForceCompact()) }},
		"stats":    {0, 0, (*Server).stats},
		"health":   {0, 0, (*Server).health},

		// Analytics
		"analyze":     {1, 1, (*Server).analyze},
		"hotkeys":     {0, 1, (*Server).hotKeys},
		"suggest-ttl": {1, 1, (*Server).suggestTTL},
		"anomalies":   {0, 0, (*Server).anomalies},
	}
}

// lookup finds a command by name in any case, without allocating
func lookup(name string) (command, bool) {
	var lower [16]byte
	if len(name) > len(lower) {
		return command{}, false
	}
	for i := range len(name) {
		c := name[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}
	cmd, ok := commands[string(lower[:len(name)])]
	return cmd, ok
}

// execute runs one command and writes its reply to c.w. It returns an error if
// the connection has to be closed.
func (s *Server) execute(c *session, args []string) error {
	name, args := args[0], args[1:]
	cmd, ok := lookup(name)
	switch {
	case !ok:
		// A web page can make a browser send an HTTP request to a local server,
		// with commands in its body. Stop at the first line of the request.
		if upper := strings.ToUpper(name); upper == "POST" || upper == "HOST:" {
			return errors.New("received an HTTP request")
		}
		c.w.Error(resp.Error(fmt.Sprintf("ERR unknown command '%.128s'", name)))
	case len(args) < cmd.minArgs || len(args) > cmd.maxArgs:
		c.wrongArgs(name)
	default:
		cmd.run(s, c, args)
	}
	return nil
}

func (c *session) wrongArgs(name string) {
	c.w.Error(resp.Error("ERR wrong number of arguments for '" + strings.ToLower(name) + "' command"))
}

func (c *session) fail(err error) {
	c.w.Error(resp.Error("ERR " + err.Error()))
}

// status replies OK, or with the error if there is one
func (c *session) status(err error) {
	if err != nil {
		c.fail(err)
		return
	}
	c.w.Simple("OK")
}

// number replies with n, or with the error if there is one
func (c *session) number(n int64, err error) {
	if err != nil {
		c.fail(err)
		return
	}
	c.w.Int(n)
}

func toInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// parseTTL parses a TTL argument in seconds, or replies with an error and
// returns false.
func (c *session) parseTTL(arg string) (time.Duration, bool) {
	seconds, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		c.w.Error(errNotInteger)
		return 0, false
	}
	if seconds <= 0 || seconds > maxTTLSeconds {
		c.w.Error("ERR invalid expire time")
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}

// Strings

func (s *Server) get(c *session, args []string) {
	s.value(c, args[0])
}

func (s *Server) value(c *session, key string) {
	if value, ok := s.engine.Get(key); ok {
		c.w.Bulk(value)
	} else {
		c.w.Null()
	}
}

func (s *Server) set(c *session, args []string) {
	if len(args) > 2 {
		c.w.Error(errSyntax)
		return
	}
	c.status(s.engine.Set(args[0], args[1]))
}

func (s *Server) setEx(c *session, args []string) {
	ttl, ok := c.parseTTL(args[1])
	if !ok {
		return
	}
	c.status(s.engine.SetWithTTL(args[0], args[2], ttl))
}

func (s *Server) appendTo(c *session, args []string) {
	n, err := s.engine.Append(args[0], args[1])
	c.number(int64(n), err)
}

func (s *Server) strlen(c *session, args []string) {
	value, _ := s.engine.Get(args[0])
	c.w.Int(int64(len(value)))
}

func (s *Server) incrBy(c *session, args []string, sign int64) {
	delta, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || delta == math.MinInt64 && sign < 0 { // which has no positive counterpart
		c.w.Error(errNotInteger)
		return
	}
	c.number(s.engine.IncrBy(args[0], sign*delta))
}

func (s *Server) mget(c *session, args []string) {
	c.w.Array(len(args))
	for _, key := range args {
		s.value(c, key)
	}
}

func (s *Server) mset(c *session, args []string) {
	if len(args)%2 != 0 {
		c.wrongArgs("mset")
		return
	}
	for i := 0; i < len(args); i += 2 {
		if err := s.engine.Set(args[i], args[i+1]); err != nil {
			c.fail(err)
			return
		}
	}
	c.w.Simple("OK")
}

// Keys

func (s *Server) del(c *session, args []string) {
	deleted := int64(0)
	for _, key := range args {
		ok, err := s.engine.Delete(key)
		if err != nil {
			c.fail(err)
			return
		}
		deleted += toInt(ok)
	}
	c.w.Int(deleted)
}

func (s *Server) exists(c *session, args []string) {
	found := int64(0)
	for _, key := range args {
		_, ok := s.engine.ExpiresAt(key)
		found += toInt(ok)
	}
	c.w.Int(found)
}

func (s *Server) typeOf(c *session, args []string) {
	if _, ok := s.engine.ExpiresAt(args[0]); ok {
		c.w.Simple("string")
	} else {
		c.w.Simple("none")
	}
}

func (s *Server) expire(c *session, args []string) {
	ttl, ok := c.parseTTL(args[1])
	if !ok {
		return
	}
	exists, err := s.engine.Expire(args[0], ttl)
	c.number(toInt(exists), err)
}

func (s *Server) ttl(c *session, args []string) {
	expiresAt, ok := s.engine.ExpiresAt(args[0])
	switch {
	case !ok:
		c.w.Int(-2)
	case expiresAt == 0:
		c.w.Int(-1)
	default:
		remaining := time.Until(time.Unix(0, expiresAt))
		c.w.Int(int64(max(remaining, 0).Round(time.Second) / time.Second))
	}
}

func (s *Server) persist(c *session, args []string) {
	ok, err := s.engine.Persist(args[0])
	c.number(toInt(ok), err)
}

func (s *Server) keys(c *session, args []string) {
	c.w.Strings(s.engine.Keys(args[0]))
}

func (s *Server) scan(c *session, args []string) {
	cursor, err := strconv.Atoi(args[0])
	if err != nil || cursor < 0 {
		c.w.Error("ERR invalid cursor")
		return
	}
	pattern, count := "*", 10
	for options := args[1:]; len(options) > 0; options = options[2:] {
		if len(options) < 2 {
			c.w.Error(errSyntax)
			return
		}
		switch value := options[1]; strings.ToUpper(options[0]) {
		case "MATCH":
			pattern = value
		case "COUNT":
			if count, err = strconv.Atoi(value); err != nil {
				c.w.Error(errNotInteger)
				return
			}
			if count < 1 {
				c.w.Error(errSyntax)
				return
			}
		default:
			c.w.Error(errSyntax)
			return
		}
	}
	next, keys := s.engine.Scan(cursor, pattern, count)
	c.w.Array(2)
	c.w.Bulk(strconv.Itoa(next))
	c.w.Strings(keys)
}

// Connection

func (s *Server) ping(c *session, args []string) {
	if len(args) > 0 {
		c.w.Bulk(args[0])
	} else {
		c.w.Simple("PONG")
	}
}

func (s *Server) quit(c *session, _ []string) {
	c.w.Simple("OK")
	c.quit = true
}

// hello describes the server and switches the protocol version
func (s *Server) hello(c *session, args []string) {
	if len(args) > 0 {
		if args[0] != "2" && args[0] != "3" {
			c.w.Error("NOPROTO unsupported protocol version")
			return
		}
		for options := args[1:]; len(options) > 0; options = options[2:] {
			if len(options) < 2 || !strings.EqualFold(options[0], "SETNAME") {
				c.w.Error(errSyntax)
				return
			}
			if !c.setName(options[1]) {
				return
			}
		}
		c.w.RESP3 = args[0] == "3"
	}
	proto := int64(2)
	if c.w.RESP3 {
		proto = 3
	}
	c.w.Map(7)
	c.w.Bulk("server")
	c.w.Bulk("kvlite")
	c.w.Bulk("version")
	c.w.Bulk(version.Version)
	c.w.Bulk("proto")
	c.w.Int(proto)
	c.w.Bulk("id")
	c.w.Int(c.id)
	c.w.Bulk("mode")
	c.w.Bulk("standalone")
	c.w.Bulk("role")
	c.w.Bulk("master")
	c.w.Bulk("modules")
	c.w.Array(0)
}

// setName names the connection, or replies with an error and returns false
func (c *session) setName(name string) bool {
	for i := range len(name) {
		if name[i] <= ' ' || name[i] > '~' {
			c.w.Error("ERR Client names cannot contain spaces, newlines or special characters.")
			return false
		}
	}
	c.name = name
	return true
}

func (s *Server) client(c *session, args []string) {
	switch sub := strings.ToUpper(args[0]); {
	case sub == "SETNAME" && len(args) == 2:
		if c.setName(args[1]) {
			c.w.Simple("OK")
		}
	case sub == "GETNAME" && len(args) == 1:
		if c.name == "" {
			c.w.Null()
		} else {
			c.w.Bulk(c.name)
		}
	case sub == "ID" && len(args) == 1:
		c.w.Int(c.id)
	case sub == "SETINFO" && len(args) == 3:
		c.w.Simple("OK") // library name and version, only informational
	default:
		c.unknownSubcommand("client", args[0])
	}
}

func (c *session) unknownSubcommand(name, sub string) {
	c.w.Error(resp.Error(fmt.Sprintf("ERR unknown subcommand or wrong number of arguments for '%.128s' in '%s' command", sub, name)))
}

func (s *Server) selectDB(c *session, args []string) {
	if args[0] != "0" {
		c.w.Error("ERR DB index is out of range (kvlite only has database 0)")
		return
	}
	c.w.Simple("OK")
}

// command answers the questions redis-cli asks when it starts. kvlite doesn't
// publish command details, for which redis-cli has its own table.
func (s *Server) command(c *session, args []string) {
	switch {
	case len(args) == 0:
		c.w.Array(0)
	case strings.EqualFold(args[0], "DOCS"):
		c.w.Map(0)
	case strings.EqualFold(args[0], "COUNT") && len(args) == 1:
		c.w.Int(int64(len(commands)))
	default:
		c.unknownSubcommand("command", args[0])
	}
}

// Server

// info replies in the format of Redis, which clients parse, for example to
// check whether the server is still loading its data.
func (s *Server) info(c *session, args []string) {
	stats := s.engine.CompactionStats()
	_, walErr := s.engine.WALSize()
	_, port, _ := net.SplitHostPort(s.Addr())

	sections := []struct {
		name  string
		lines []string
	}{
		{"Server", []string{
			"redis_version:" + redisVersion,
			"redis_mode:standalone",
			"kvlite_version:" + version.Version,
			"os:" + runtime.GOOS + " " + runtime.GOARCH,
			fmt.Sprintf("process_id:%d", os.Getpid()),
			"tcp_port:" + port,
			fmt.Sprintf("uptime_in_seconds:%d", int64(time.Since(s.started).Seconds())),
		}},
		{"Clients", []string{
			fmt.Sprintf("connected_clients:%d", s.activeConns.Load()),
			fmt.Sprintf("maxclients:%d", s.cfg.MaxConnections),
		}},
		{"Persistence", []string{
			"loading:0", // connections are only accepted after loading
			fmt.Sprintf("wal_healthy:%d", toInt(walErr == nil)),
			fmt.Sprintf("wal_size:%d", stats["wal_size"]),
			fmt.Sprintf("wal_entries:%d", stats["wal_entries"]),
		}},
		{"Stats", []string{
			fmt.Sprintf("expired_keys:%d", stats["ttl_total_expired"]),
		}},
		{"Keyspace", nil},
	}
	if n := s.engine.Len(); n > 0 {
		sections[len(sections)-1].lines = []string{fmt.Sprintf("db0:keys=%d", n)}
	}

	var b strings.Builder
	for _, section := range sections {
		if !wantsSection(args, section.name) {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString("# " + section.name + "\r\n")
		for _, line := range section.lines {
			b.WriteString(line + "\r\n")
		}
	}
	c.w.Bulk(b.String())
}

func wantsSection(wanted []string, name string) bool {
	for _, w := range wanted {
		switch w = strings.ToLower(w); w {
		case strings.ToLower(name), "all", "default", "everything":
			return true
		}
	}
	return len(wanted) == 0
}

func (s *Server) config(c *session, args []string) {
	if !strings.EqualFold(args[0], "GET") || len(args) < 2 {
		c.unknownSubcommand("config", args[0])
		return
	}
	found := []string{}
	for _, name := range args[1:] {
		switch name = strings.ToLower(name); name {
		case "host":
			found = append(found, name, s.cfg.Host)
		case "port":
			found = append(found, name, strconv.Itoa(s.cfg.Port))
		case "max_connections", "maxclients":
			found = append(found, name, strconv.Itoa(s.cfg.MaxConnections))
		case "appendonly": // redis-benchmark asks for this and save
			found = append(found, name, "yes")
		case "save":
			found = append(found, name, "")
		}
	}
	c.w.Map(len(found) / 2)
	for _, item := range found {
		c.w.Bulk(item)
	}
}

func (s *Server) clear(c *session, args []string) {
	if len(args) > 0 && !strings.EqualFold(args[0], "SYNC") && !strings.EqualFold(args[0], "ASYNC") {
		c.w.Error(errSyntax)
		return
	}
	c.status(s.engine.Clear())
}

func (s *Server) stats(c *session, _ []string) {
	stats := s.engine.CompactionStats()
	fields := []struct {
		name  string
		value any
	}{
		{"keys", int64(s.engine.Len())},
		{"connections", int64(s.activeConns.Load())},
		{"wal_size", stats["wal_size"]},
		{"wal_entries", stats["wal_entries"]},
		{"needs_compaction", toInt(stats["needs_compaction"].(bool))},
		{"ttl_expired", stats["ttl_total_expired"]},
		{"ttl_checks", stats["ttl_checks"]},
		{"reads", stats["total_reads"]}, // these two only with analytics
		{"writes", stats["total_writes"]},
	}
	if !s.engine.AnalyticsEnabled() {
		fields = fields[:len(fields)-2]
	}
	c.w.Map(len(fields))
	for _, f := range fields {
		c.w.Bulk(f.name)
		c.w.Int(f.value.(int64))
	}
}

func (s *Server) health(c *session, _ []string) {
	walSize, walErr := s.engine.WALSize()
	status := "healthy"
	if walErr != nil {
		status = "degraded"
	}
	c.w.Bulk(fmt.Sprintf(`{"status":"%s","keys":%d,"connections":%d,"wal_size":%d,"wal_healthy":%v}`,
		status, s.engine.Len(), s.activeConns.Load(), walSize, walErr == nil))
}

// Analytics

func (s *Server) analyze(c *session, args []string) {
	if !s.engine.AnalyticsEnabled() {
		c.w.Error(errNoAnalytics)
		return
	}
	stats := s.engine.GetKeyStats(args[0])
	if stats == nil {
		c.w.Null()
		return
	}
	c.w.Map(4)
	c.w.Bulk("reads")
	c.w.Int(stats.Reads)
	c.w.Bulk("writes")
	c.w.Int(stats.Writes)
	c.w.Bulk("last_access")
	c.w.Bulk(stats.LastAccess.Format(time.RFC3339))
	c.w.Bulk("created")
	c.w.Bulk(stats.CreatedAt.Format(time.RFC3339))
}

func (s *Server) hotKeys(c *session, args []string) {
	if !s.engine.AnalyticsEnabled() {
		c.w.Error(errNoAnalytics)
		return
	}
	count := 10
	if len(args) > 0 {
		var err error
		if count, err = strconv.Atoi(args[0]); err != nil || count < 1 {
			c.w.Error(errNotInteger)
			return
		}
	}
	hot := s.engine.GetHotKeys(count)
	c.w.Array(len(hot))
	for _, stats := range hot {
		c.w.Array(3)
		c.w.Bulk(stats.Key)
		c.w.Int(stats.Reads)
		c.w.Int(stats.Writes)
	}
}

func (s *Server) suggestTTL(c *session, args []string) {
	if !s.engine.AnalyticsEnabled() {
		c.w.Error(errNoAnalytics)
		return
	}
	if ttl := s.engine.SuggestTTL(args[0]); ttl > 0 {
		c.w.Int(int64(ttl / time.Second))
	} else {
		c.w.Null()
	}
}

func (s *Server) anomalies(c *session, _ []string) {
	if !s.engine.AnalyticsEnabled() {
		c.w.Error(errNoAnalytics)
		return
	}
	c.w.Strings(s.engine.DetectAnomalies())
}
