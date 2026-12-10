package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The tests in this file need the throwaway replica set from testdata/mongo.sh.
// `make test-mongo` starts it, sets MONGOQUERY_TEST_MONGO and cleans up; without
// that variable they are skipped.
const (
	testPrimary   = "localhost:37111"
	testSecondary = "localhost:37112"
)

func requireMongo(t *testing.T) {
	t.Helper()
	if os.Getenv("MONGOQUERY_TEST_MONGO") == "" {
		t.Skip("run `make test-mongo`")
	}
}

func useURI(t *testing.T, uri string) {
	t.Helper()
	config := filepath.Join(t.TempDir(), "config.yaml")
	data := "environments: {test: {services: {app: {uri: \"" + uri + "\"}}}}\n"
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MONGOQUERY_CONFIG", config)
}

// useMongo points the config at the secondary, as a user with only the read
// role, and returns an admin client that sees every operation there.
func useMongo(t *testing.T) *mongo.Client {
	t.Helper()
	requireMongo(t)
	useURI(t, "mongodb://ro:ro@"+deafProxy(t, testSecondary)+"/t?authSource=admin&directConnection=true")
	admin, err := mongo.Connect(options.Client().ApplyURI("mongodb://root:root@" + testSecondary + "/admin?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Disconnect(context.Background()) })
	return admin
}

// deafProxy forwards to host but keeps the server side open after the client
// leaves, as some proxies and NATs do, so the server can't notice by itself
// that the client is gone.
func deafProxy(t *testing.T, host string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", host)
			if err != nil {
				in.Close()
				continue
			}
			t.Cleanup(func() { up.Close() })
			go func() { _, _ = io.Copy(up, in) }()
			go func() { _, _ = io.Copy(in, up); _, _ = io.Copy(io.Discard, up) }()
		}
	}()
	return l.Addr().String()
}

func waitRunning(t *testing.T, admin *mongo.Client, want bool, within time.Duration) {
	t.Helper()
	ctx := context.Background()
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		cursor, err := admin.Database("admin").Aggregate(ctx, mongo.Pipeline{
			{{Key: "$currentOp", Value: bson.D{{Key: "allUsers", Value: true}}}},
			{{Key: "$match", Value: bson.D{{Key: "ns", Value: "t.big"}, {Key: "active", Value: true}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var ops []bson.M
		if err := cursor.All(ctx, &ops); err != nil {
			t.Fatal(err)
		}
		if (len(ops) > 0) == want {
			return
		}
	}
	t.Fatalf("after %s, query running on the server: want %v", within, want)
}

func query(command, collection string, rest ...string) []string {
	return append([]string{command, "--env", "test", "--service", "app", "--collection", collection}, rest...)
}

// slowPipeline would run for hours: it scans big once per document of big.
const slowPipeline = `[{"$lookup":{"from":"big","let":{"a":"$s"},"pipeline":[{"$match":{"$expr":{"$eq":["$pad","$$a"]}}}],"as":"x"}},{"$group":{"_id":null,"n":{"$sum":1}}}]`

func TestInterruptEndsQueryOnServer(t *testing.T) {
	admin := useMongo(t)
	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()
	done := make(chan error, 1)
	go func() { done <- cmdAggregate(ctx, query("", "big", "--pipeline", slowPipeline)[1:]) }()
	waitRunning(t, admin, true, 10*time.Second)
	interrupt()
	if err := <-done; err == nil {
		t.Fatal("an interrupted query must fail")
	}
	waitRunning(t, admin, false, 3*time.Second)
}

func TestTimeoutEndsQueryOnServer(t *testing.T) {
	admin := useMongo(t)
	if err := run(query("aggregate", "big", "--timeout", "2", "--pipeline", slowPipeline)); err == nil {
		t.Fatal("expected the time limit to fail the query")
	}
	waitRunning(t, admin, false, 2*time.Second)
}

func TestEveryCommandCarriesMaxTimeMS(t *testing.T) {
	useMongo(t)
	var mu sync.Mutex
	seen := map[string]bool{}
	commandHook = func(e *event.CommandStartedEvent) {
		switch e.CommandName {
		case "endSessions", "killSessions", "killCursors", "getMore": // getMore spends its cursor's limit
			return
		}
		mu.Lock()
		defer mu.Unlock()
		seen[e.CommandName] = true
		if _, err := e.Command.LookupErr("maxTimeMS"); err != nil {
			t.Errorf("%s was sent without maxTimeMS", e.CommandName)
		}
	}
	defer func() { commandHook = nil }()
	shrinkBigCollection(t)
	for _, args := range [][]string{
		query("find", "big", "--query", `{"u":3}`, "--count"),
		query("aggregate", "small", "--pipeline", `[{"$lookup":{"from":"big","localField":"u","foreignField":"u","as":"x"}},{"$count":"n"}]`),
		query("count", "big"), // estimated
		query("distinct", "small", "--field", "name"),
		{"collections", "--env", "test", "--service", "app"},
	} {
		if err := run(args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
	for _, name := range []string{"find", "aggregate", "count", "distinct", "explain", "collStats", "listIndexes", "listCollections"} {
		if !seen[name] {
			t.Errorf("%s was never sent", name)
		}
	}
}

func shrinkBigCollection(t *testing.T) {
	original := bigCollection
	bigCollection = 10 << 20
	t.Cleanup(func() { bigCollection = original })
}

func TestRefusesScansOfBigCollections(t *testing.T) {
	useMongo(t)
	shrinkBigCollection(t)
	aggregate := func(collection, pipeline string, rest ...string) []string {
		return append(query("aggregate", collection, "--pipeline", pipeline), rest...)
	}
	for _, tt := range []struct {
		args []string
		ok   bool
	}{
		{query("find", "big"), true}, // a sample
		{query("find", "big", "--count"), false},
		{query("find", "big", "--query", `{"u":5}`, "--count"), true},
		{query("find", "big", "--query", `{"s":3}`), false},
		{query("find", "big", "--query", `{"s":3}`, "--allow-scan"), true},
		{query("find", "big", "--query", `{"s":3}`, "--explain"), true},
		{query("find", "big", "--sort", `{"s":1}`), false},
		{query("find", "small", "--query", `{"name":"n3"}`), true},
		{query("count", "big", "--query", `{"s":3}`), false},
		{query("distinct", "big", "--field", "s"), false},
		{aggregate("big", `[{"$group":{"_id":"$s"}}]`), false},
		{aggregate("big", `[{"$group":{"_id":"$s"}}]`, "--allow-scan"), true},
		{aggregate("big", `[{"$match":{"u":{"$lt":9}}},{"$group":{"_id":"$s"}}]`), true},
		{aggregate("small", `[{"$lookup":{"from":"big","localField":"u","foreignField":"u","as":"x"}},{"$limit":2}]`), true},
		{aggregate("small", `[{"$lookup":{"from":"big","localField":"u","foreignField":"v","as":"x"}},{"$limit":2}]`), false}, // sparse index
		{aggregate("small", `[{"$unionWith":"big"},{"$limit":2}]`), false},
	} {
		t.Run(strings.Join(append(tt.args[:1:1], tt.args[6:]...), " "), func(t *testing.T) {
			stdout, stderr, err := captureCommand(t, func() error { return run(tt.args) })
			if tt.ok && (err != nil || stderr != "") {
				t.Fatalf("want success, got %v: %s", err, stderr)
			}
			if !tt.ok && (!errors.Is(err, errScan) || stdout != "") {
				t.Fatalf("want a refusal, got %v: %s", err, stdout)
			}
		})
	}
}

func TestCountOfBigCollectionIsLabeledAnEstimate(t *testing.T) {
	useMongo(t)
	for _, tt := range []struct {
		big          bool
		format, want string
	}{
		{false, "text", "matched: 200000"},
		{true, "text", "estimate: 200000"},
		{true, "json", `"estimate"`},
	} {
		if tt.big {
			shrinkBigCollection(t)
		}
		stdout, _, err := captureCommand(t, func() error { return run(query("count", "big", "--format", tt.format)) })
		if err != nil || !strings.Contains(stdout, tt.want) || tt.big == strings.Contains(stdout, "matched") {
			t.Errorf("want %q, got %q (%v)", tt.want, stdout, err)
		}
	}
}

func TestExplainShowsPlanWithoutRunning(t *testing.T) {
	useMongo(t)
	commandHook = func(e *event.CommandStartedEvent) {
		if e.CommandName == "find" || e.CommandName == "aggregate" || e.CommandName == "distinct" {
			t.Errorf("--explain ran %s", e.CommandName)
		}
	}
	defer func() { commandHook = nil }()
	for want, args := range map[string][]string{
		"indexes: u_1":      query("find", "big", "--query", `{"u":5}`, "--explain"),
		"full scans: t.big": query("aggregate", "big", "--pipeline", `[{"$group":{"_id":"$s"}}]`, "--explain"),
		"stages: ":          query("count", "big", "--explain"),
		`"queryPlanner"`:    query("distinct", "big", "--field", "s", "--explain", "--format", "json"),
	} {
		stdout, stderr, err := captureCommand(t, func() error { return run(args) })
		if err != nil || stderr != "" || !strings.Contains(stdout, want) {
			t.Errorf("%v: want %q, got %q, %q (%v)", args, want, stdout, stderr, err)
		}
	}
}

func TestReadsFromSecondary(t *testing.T) {
	requireMongo(t)
	useURI(t, "mongodb://ro:ro@"+testPrimary+"/t?authSource=admin&replicaSet=rs")
	for range 10 {
		commandHook = func(e *event.CommandStartedEvent) {
			if e.CommandName == "find" && !strings.HasPrefix(e.ConnectionID, testSecondary) {
				t.Errorf("find went to %s", e.ConnectionID)
			}
		}
		if err := run(query("find", "small", "--limit", "1")); err != nil {
			t.Error(err)
		}
	}
	commandHook = nil
}

// When a remote caller disconnects, the pipes to it close too. Reporting the
// error then must not kill the process before it ends the query.
func TestStoppingWithClosedOutputEndsQueryOnServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs SIGTERM")
	}
	admin := useMongo(t)
	bin := filepath.Join(t.TempDir(), "mongoquery")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	cmd := exec.Command(bin, query("aggregate", "big", "--pipeline", slowPipeline)...)
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	waitRunning(t, admin, true, 10*time.Second)
	reader.Close()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	waitRunning(t, admin, false, 3*time.Second)
}
