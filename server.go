package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	// secondaryWait bounds the wait for a replica set's secondaries to answer.
	secondaryWait = 5 * time.Second
	// killTimeout bounds the cleanup that ends an abandoned query.
	killTimeout = 5 * time.Second
)

// conn is a connection to one configured service. Every command runs in one
// explicit session, so whatever is still running can be ended on the server.
type conn struct {
	client *mongo.Client
	db     *mongo.Database
	sess   *mongo.Session
	opts   *options.ClientOptions

	mu   sync.Mutex
	host string // server that received the last command
}

// commandHook lets tests see every command sent.
var commandHook func(*event.CommandStartedEvent)

// open connects to env/service. The returned context carries the session and
// the deadline, and done must be called when the command finishes.
//
// The driver turns the deadline into maxTimeMS, except on Collection.Find and
// Collection.Aggregate, where a timed-out query would run on. That's why
// queries go through conn.run and conn.runCursor.
func open(parent context.Context, cfg *Config, t targetFlags, timeoutSec int) (ctx context.Context, c *conn, done func(), err error) {
	svc, err := cfg.resolve(t.env, t.service)
	if err != nil {
		return nil, nil, nil, err
	}
	dbName := svc.Database
	if dbName == "" {
		dbName = parseDBFromURI(svc.URI)
	}
	if dbName == "" {
		return nil, nil, nil, fmt.Errorf("no database in uri or config for %s/%s", t.env, t.service)
	}

	c = &conn{}
	found := make(chan struct{})
	var once sync.Once
	c.opts = options.Client().ApplyURI(svc.URI).
		SetReadPreference(readpref.SecondaryPreferred()).
		SetMonitor(&event.CommandMonitor{Started: c.commandStarted}).
		SetServerMonitor(&event.ServerMonitor{TopologyDescriptionChanged: func(e *event.TopologyDescriptionChangedEvent) {
			if secondariesKnown(e.NewDescription) {
				once.Do(func() { close(found) })
			}
		}})
	if c.client, err = mongo.Connect(c.opts); err != nil {
		return nil, nil, nil, fmt.Errorf("connect failed: %w", err)
	}
	if c.sess, err = c.client.StartSession(options.Session().SetCausalConsistency(false)); err != nil {
		_ = c.client.Disconnect(context.Background())
		return nil, nil, nil, fmt.Errorf("session failed: %w", err)
	}
	c.db = c.client.Database(dbName)

	ctx, cancel := context.WithTimeout(parent, time.Duration(timeoutSec)*time.Second)
	// secondaryPreferred takes the primary when it answers first.
	select {
	case <-found:
	case <-time.After(secondaryWait):
	case <-ctx.Done():
	}
	done = func() {
		// Before cancel, the context only ends on the time limit or a signal.
		if ctx.Err() != nil {
			c.kill()
		}
		cancel()
		end, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		c.sess.EndSession(end)
		_ = c.client.Disconnect(end)
	}
	return mongo.NewSessionContext(ctx, c.sess), c, done, nil
}

// secondariesKnown reports whether waiting longer can't turn up a secondary.
func secondariesKnown(d event.TopologyDescription) bool {
	switch d.Kind {
	case "Single", "Sharded", "LoadBalanced":
		return true
	}
	pending := len(d.Servers) == 0
	for _, s := range d.Servers {
		switch s.Kind {
		case "RSSecondary":
			return true
		case "Unknown":
			pending = true
		}
	}
	return !pending
}

func (c *conn) commandStarted(_ context.Context, e *event.CommandStartedEvent) {
	host, _, _ := strings.Cut(e.ConnectionID, "[-") // "host:port[-n]"
	c.mu.Lock()
	c.host = host
	c.mu.Unlock()
	if commandHook != nil {
		commandHook(e)
	}
}

// kill ends whatever this session still runs on the server that got the last
// command. Any user may kill their own sessions. It's best effort: if the
// server can't be reached, maxTimeMS ends the query.
func (c *conn) kill() {
	c.mu.Lock()
	host := c.host
	c.mu.Unlock()
	if host == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), killTimeout)
	defer cancel()
	// Connect directly: a query on a secondary can only be ended there.
	direct := options.Client().SetHosts([]string{host}).SetDirect(true)
	if c.opts.Auth != nil {
		direct.SetAuth(*c.opts.Auth)
	}
	if c.opts.TLSConfig != nil {
		direct.SetTLSConfig(c.opts.TLSConfig)
	}
	if c.opts.ServerAPIOptions != nil {
		direct.SetServerAPIOptions(c.opts.ServerAPIOptions)
	}
	client, err := mongo.Connect(direct)
	if err != nil {
		return
	}
	defer func() { _ = client.Disconnect(ctx) }()
	_ = client.Database("admin").RunCommand(ctx,
		bson.D{{Key: "killSessions", Value: bson.A{c.sess.ID()}}},
		options.RunCmd().SetReadPreference(readpref.Nearest())).Err()
}

func (c *conn) run(ctx context.Context, cmd bson.D) (bson.D, error) {
	var res bson.D
	err := c.db.RunCommand(ctx, cmd, options.RunCmd().SetReadPreference(readpref.SecondaryPreferred())).Decode(&res)
	return res, err
}

func (c *conn) runCursor(ctx context.Context, cmd bson.D) (*mongo.Cursor, error) {
	return c.db.RunCommandCursor(ctx, cmd, options.RunCmd().SetReadPreference(readpref.SecondaryPreferred()))
}

func aggregateCommand(collection string, pipeline bson.A) bson.D {
	return bson.D{{Key: "aggregate", Value: collection}, {Key: "pipeline", Value: pipeline}, {Key: "cursor", Value: bson.D{}}}
}

func countCommand(collection string, filter bson.D) bson.D {
	return aggregateCommand(collection, bson.A{
		bson.D{{Key: "$match", Value: filter}},
		bson.D{{Key: "$group", Value: bson.D{{Key: "_id", Value: 1}, {Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}}}}},
	})
}

func (c *conn) count(ctx context.Context, collection string, filter bson.D) (int64, error) {
	cursor, err := c.runCursor(ctx, countCommand(collection, filter))
	if err != nil {
		return 0, err
	}
	var rows []bson.D
	if err := cursor.All(ctx, &rows); err != nil || len(rows) == 0 {
		return 0, err
	}
	n, _ := toInt(get(rows[0], "n"))
	return n, nil
}

// failure describes a failed query, naming the time limit when that's the cause.
func failure(op string, err error, timeoutSec int) string {
	switch {
	case isScan(err):
		return fmt.Sprintf("%s %s", op, err)
	case errors.Is(err, context.Canceled):
		return op + " stopped: interrupted"
	case mongo.IsTimeout(err), errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("%s failed: hit the %d s time limit (%s)", op, timeoutSec, err)
	}
	return fmt.Sprintf("%s failed: %s", op, err)
}

const narrowHelp = "Filter on an indexed field, narrow the range, or fetch ids first and query them with $in"

// failureHelp suggests what to do about a failed query; otherwise is the hint
// for an error from the server.
func failureHelp(err error, otherwise string) string {
	narrow := narrowHelp
	switch {
	case isScan(err):
		if l, err := loadLimits(); err == nil && l.allowScan {
			narrow += "; --allow-scan runs it anyway"
		}
		return narrow
	case errors.Is(err, context.Canceled):
		return ""
	case mongo.IsTimeout(err), errors.Is(err, context.DeadlineExceeded):
		return narrow + "; --explain shows the plan without running the query"
	}
	return otherwise
}
