package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/event"
)

func TestEnvironmentLimits(t *testing.T) {
	newMongoStub(t, false)
	for _, tt := range []struct {
		name, value, flag, stderr string
		ok                        bool
	}{
		{"MONGOQUERY_MAX_TIMEOUT", "5", "--timeout=900", "lowered from 900 to 5 s", true},
		{"MONGOQUERY_MAX_TIMEOUT", "60", "--timeout=5", "", true},
		{"MONGOQUERY_MAX_TIMEOUT", "1m", "--timeout=5", "must be a positive number", false},
		{"MONGOQUERY_ALLOW_SCAN", "false", "--allow-scan", "--allow-scan is disabled", false},
		{"MONGOQUERY_ALLOW_SCAN", "false", "--full", "", true},
		{"MONGOQUERY_ALLOW_SCAN", "nope", "--full", "must be true or false", false},
	} {
		t.Run(tt.name+"="+tt.value+" "+tt.flag, func(t *testing.T) {
			t.Setenv(tt.name, tt.value)
			_, stderr, err := captureCommand(t, func() error {
				return run([]string{"find", "--env", "test", "--service", "app", "--collection", "users", tt.flag})
			})
			if (err == nil) != tt.ok || !strings.Contains(stderr, tt.stderr) || (tt.stderr == "") != (stderr == "") {
				t.Fatalf("want ok=%v and %q, got %v and %q", tt.ok, tt.stderr, err, stderr)
			}
		})
	}
}

func TestWatchParentCancelsWhenParentIsGone(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	watchParent(ctx, cancel, -1) // not this process's parent
	if ctx.Err() != context.Canceled {
		t.Fatalf("want canceled, got %v", ctx.Err())
	}
}

func TestSecondariesKnown(t *testing.T) {
	for _, tt := range []struct {
		kind    string
		servers string
		want    bool
	}{
		{"Single", "Unknown", true},
		{"Sharded", "Mongos", true},
		{"Unknown", "Unknown", false},
		{"ReplicaSetWithPrimary", "RSPrimary Unknown", false},
		{"ReplicaSetWithPrimary", "RSPrimary RSSecondary Unknown", true},
		{"ReplicaSetWithPrimary", "RSPrimary", true}, // a one-member set must not wait
		{"ReplicaSetNoPrimary", "", false},
	} {
		d := event.TopologyDescription{Kind: tt.kind}
		for _, kind := range strings.Fields(tt.servers) {
			d.Servers = append(d.Servers, event.ServerDescription{Kind: kind})
		}
		if got := secondariesKnown(d); got != tt.want {
			t.Errorf("%s [%s]: got %v, want %v", tt.kind, tt.servers, got, tt.want)
		}
	}
}
