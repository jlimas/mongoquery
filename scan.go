package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// bigCollection is the uncompressed size above which a full scan is refused.
var bigCollection int64 = 1 << 30

// sampleDocs is how many documents an unfiltered read may walk and still count
// as a sample instead of a scan.
const sampleDocs = 100_000

var errScan = errors.New("refused")

func isScan(err error) bool { return errors.Is(err, errScan) }

// checkScan refuses cmd when its plan reads a whole big collection. If the plan
// or the size can't be read, the query runs, within its time limit.
func (c *conn) checkScan(ctx context.Context, cmd bson.D) error {
	res, err := c.explain(ctx, cmd)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// An invalid query fails again, with its own error, when it runs.
		fmt.Fprintf(os.Stderr, "warning: couldn't check the query plan: %s\n", err)
		return nil
	}
	for _, ns := range readPlan(res).scans {
		collection := strings.TrimPrefix(ns, c.db.Name()+".")
		if size := c.dataSize(ctx, collection); size > bigCollection {
			return fmt.Errorf("%w: it would scan all of %s (%s)", errScan, collection, humanSize(size))
		}
	}
	return nil
}

// checkPipeline is checkScan for aggregations, joined collections included.
// explain doesn't show the plan of the joined side, so for that it looks at
// the indexes: a big collection needs one that certainly serves the join.
func (c *conn) checkPipeline(ctx context.Context, collection string, pipeline bson.A, limit int) error {
	for _, j := range findJoins(pipeline) {
		size := c.dataSize(ctx, j.collection)
		if size <= bigCollection || (j.field != "" && c.indexed(ctx, j.collection, j.field)) {
			continue
		}
		return fmt.Errorf("%w: %s may scan all of %s (%s)", errScan, j.stage, j.collection, humanSize(size))
	}
	if samplePipeline(pipeline, limit) {
		return nil
	}
	return c.checkScan(ctx, aggregateCommand(collection, pipeline))
}

// explain asks for the query plan without running the query.
func (c *conn) explain(ctx context.Context, cmd bson.D) (bson.D, error) {
	return c.run(ctx, bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: "queryPlanner"}})
}

// plan sums up the winning plans of an explain result.
type plan struct {
	stages  []string // outermost first
	indexes []string
	scans   []string // namespaces read with a full scan
}

func readPlan(explained bson.D) plan {
	var p plan
	p.walk(explained, "")
	return p
}

func (p *plan) walk(v any, ns string) {
	switch x := v.(type) {
	case bson.D:
		if s, ok := get(x, "namespace").(string); ok {
			ns = s
		}
		if stage, ok := get(x, "stage").(string); ok {
			p.stages = append(p.stages, stage)
			if stage == "COLLSCAN" && !slices.Contains(p.scans, ns) {
				p.scans = append(p.scans, ns)
			}
			if index, ok := get(x, "indexName").(string); ok && !slices.Contains(p.indexes, index) {
				p.indexes = append(p.indexes, index)
			}
		}
		for _, e := range x {
			switch e.Key {
			case "rejectedPlans", "command", "parsedQuery":
			default:
				p.walk(e.Value, ns)
			}
		}
	case bson.A:
		for _, item := range x {
			p.walk(item, ns)
		}
	}
}

// explainOnly prints cmd's plan instead of running it.
func (c *conn) explainOnly(ctx context.Context, op string, t targetFlags, cmd bson.D, format string, q queryFlags) error {
	res, err := c.explain(ctx, cmd)
	if err != nil {
		printError(failure(op+" --explain", err, q.timeout), "")
		return err
	}
	if format == "json" {
		return writeJSON(os.Stdout, res)
	}
	p := readPlan(res)
	orNone := func(s []string) string {
		if len(s) == 0 {
			return "none"
		}
		return strings.Join(s, ", ")
	}
	o := newOut()
	o.line("plan:")
	o.line("  collection: %s.%s", c.db.Name(), t.collection)
	if size := c.dataSize(ctx, t.collection); size > 0 {
		o.line("  size: %s", humanSize(size))
	}
	o.line("  stages: %s", orNone(p.stages))
	o.line("  indexes: %s", orNone(p.indexes))
	o.line("  full scans: %s", orNone(p.scans))
	printHelp("The query was not run", "Add --format json for the complete plan")
	return nil
}

type join struct{ stage, collection, field string }

// findJoins lists the collections a pipeline joins, nested pipelines included.
// field is set only for a plain equality join, which an index can serve.
func findJoins(v any) []join {
	var out []join
	switch x := v.(type) {
	case bson.D:
		for _, e := range x {
			spec, _ := e.Value.(bson.D)
			from, _ := get(spec, "from").(string)
			field := ""
			switch e.Key {
			case "$lookup":
				field, _ = get(spec, "foreignField").(string)
			case "$graphLookup":
				field, _ = get(spec, "connectToField").(string)
			case "$unionWith":
				if from, _ = e.Value.(string); from == "" {
					from, _ = get(spec, "coll").(string)
				}
			default:
				from = ""
			}
			if from != "" {
				out = append(out, join{e.Key, from, field})
			}
			out = append(out, findJoins(e.Value)...)
		}
	case bson.A:
		for _, item := range x {
			out = append(out, findJoins(item)...)
		}
	}
	return out
}

// samplePipeline reports whether a pipeline reads only a few documents without
// any filter: one-to-one stages up to a small $limit, or to the end, where
// --limit stops the cursor.
func samplePipeline(pipeline bson.A, limit int) bool {
	for _, s := range pipeline {
		stage, ok := s.(bson.D)
		if !ok || len(stage) != 1 {
			return false
		}
		switch stage[0].Key {
		case "$project", "$addFields", "$set", "$unset", "$replaceRoot", "$replaceWith":
		case "$match":
			if filter, ok := stage[0].Value.(bson.D); !ok || len(filter) > 0 {
				return false
			}
		case "$limit":
			n, ok := toInt(stage[0].Value)
			return ok && n <= sampleDocs
		default:
			return false
		}
	}
	return limit <= sampleDocs
}

// dataSize is the collection's uncompressed size in bytes, 0 if unknown.
func (c *conn) dataSize(ctx context.Context, collection string) int64 {
	res, err := c.run(ctx, bson.D{{Key: "collStats", Value: collection}})
	if err != nil {
		return 0
	}
	n, _ := toInt(get(res, "size"))
	return n
}

// indexed reports whether a full index (not sparse or partial) starts with field.
func (c *conn) indexed(ctx context.Context, collection, field string) bool {
	cursor, err := c.runCursor(ctx, bson.D{{Key: "listIndexes", Value: collection}})
	if err != nil {
		return false
	}
	var specs []bson.D
	if err := cursor.All(ctx, &specs); err != nil {
		return false
	}
	for _, s := range specs {
		key, _ := get(s, "key").(bson.D)
		if len(key) == 0 || key[0].Key != field || get(s, "partialFilterExpression") != nil || get(s, "sparse") == true {
			continue
		}
		if _, ok := toInt(key[0].Value); ok { // not hashed, text or geo
			return true
		}
	}
	return false
}

func get(d bson.D, key string) any {
	for _, e := range d {
		if e.Key == key {
			return e.Value
		}
	}
	return nil
}

func toInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int32:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	}
	return 0, false
}

func humanSize(n int64) string {
	if n < 1<<30 {
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}
