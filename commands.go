package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type targetFlags struct {
	env, service, collection string
}

func registerTarget(fs *flag.FlagSet, t *targetFlags, withCollection bool) {
	fs.StringVar(&t.env, "env", "", "environment name from config (required)")
	fs.StringVar(&t.service, "service", "", "service name from config (required)")
	if withCollection {
		fs.StringVar(&t.collection, "collection", "", "collection name (required)")
	}
}

func (t targetFlags) validate(withCollection bool) error {
	var missing []string
	if t.env == "" {
		missing = append(missing, "--env")
	}
	if t.service == "" {
		missing = append(missing, "--service")
	}
	if withCollection && t.collection == "" {
		missing = append(missing, "--collection")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required flag(s): %s", strings.Join(missing, ", "))
	}
	return nil
}

func validateBounds(timeout, limit int, skip int64) error {
	if timeout <= 0 || time.Duration(timeout) > time.Duration(1<<63-1)/time.Second {
		return fmt.Errorf("--timeout must be positive and fit in a duration")
	}
	if limit <= 0 {
		return fmt.Errorf("--limit must be positive")
	}
	if skip < 0 {
		return fmt.Errorf("--skip must be nonnegative")
	}
	return nil
}

// collectDocuments never returns partial results after a cursor failure.
func collectDocuments(ctx context.Context, cursor *mongo.Cursor, limit int) ([]bson.M, error) {
	var docs []bson.M
	for len(docs) < limit && cursor.Next(ctx) {
		var doc bson.M
		if err := cursor.Decode(&doc); err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	return docs, nil
}

// parseDBFromURI extracts the database name from a Mongo URI.
func parseDBFromURI(uri string) string {
	i := strings.Index(uri, "://")
	if i < 0 {
		return ""
	}
	rest := uri[i+3:]
	if j := strings.Index(rest, "/"); j >= 0 {
		rest = rest[j+1:]
		if k := strings.IndexAny(rest, "?"); k >= 0 {
			rest = rest[:k]
		}
		return rest
	}
	return ""
}

// parseExtJSONDoc parses a MongoDB Extended JSON document.
func parseExtJSONDoc(s string) (bson.D, error) {
	if strings.TrimSpace(s) == "" {
		return bson.D{}, nil
	}
	var d bson.D
	if err := bson.UnmarshalExtJSON([]byte(s), false, &d); err != nil {
		return nil, fmt.Errorf("invalid query JSON: %w", err)
	}
	return d, nil
}

// parseExtJSONArray parses a MongoDB Extended JSON array (for pipelines).
func parseExtJSONArray(s string) (bson.A, error) {
	if strings.TrimSpace(s) == "" {
		return bson.A{}, nil
	}
	wrapped := []byte(`{"p":` + s + `}`)
	var w struct {
		P bson.A `bson:"p"`
	}
	if err := bson.UnmarshalExtJSON(wrapped, false, &w); err != nil {
		return nil, fmt.Errorf("invalid pipeline JSON: %w", err)
	}
	return w.P, nil
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ---------------- find ----------------

func cmdFind(parentCtx context.Context, args []string) error {
	fs := flag.NewFlagSet("find", flag.ContinueOnError)
	var t targetFlags
	registerTarget(fs, &t, true)
	query := fs.String("query", "{}", "filter as MongoDB Extended JSON")
	projection := fs.String("projection", "", "projection as MongoDB Extended JSON")
	sortFlag := fs.String("sort", "", "sort as MongoDB Extended JSON, e.g. '{\"createdAt\":-1}'")
	limit := fs.Int("limit", 20, "max documents to return")
	count := fs.Bool("count", false, "include an exact matching count (may scan many documents)")
	skip := fs.Int64("skip", 0, "documents to skip")
	fields := fs.String("fields", "", "comma-separated top-level fields to display")
	full := fs.Bool("full", false, "do not truncate string values")
	format := fs.String("format", "text", "output format: text or canonical Extended JSON (json)")
	var q queryFlags
	registerQuery(fs, &q, 30)
	fs.Usage = func() { findUsage() }
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateFormat(*format); err != nil {
		return err
	}
	if err := validateBounds(q.timeout, *limit, *skip); err != nil {
		printError(err.Error(), "")
		return err
	}
	if err := t.validate(true); err != nil {
		printError(err.Error(), "Run `mongoquery find --help` for flag reference")
		return err
	}
	filter, err := parseExtJSONDoc(*query)
	if err != nil {
		printError(err.Error(), `Example: --query '{"email":"x@y.com"}'`)
		return err
	}
	if err := validateFilter(filter); err != nil {
		printError(err.Error(), "Remove $where/$function/$accumulator from the filter")
		return err
	}
	proj, err := parseExtJSONDoc(*projection)
	if err != nil {
		printError(err.Error(), `Example: --projection '{"_id":0,"email":1}'`)
		return err
	}
	if err := scanForbidden(proj); err != nil {
		printError(err.Error(), "Remove forbidden operators from the projection")
		return err
	}
	sortDoc, err := parseExtJSONDoc(*sortFlag)
	if err != nil {
		printError(err.Error(), `Example: --sort '{"createdAt":-1}'`)
		return err
	}

	if err := q.applyLimits(); err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	ctx, c, done, err := open(parentCtx, cfg, t, q.timeout)
	if err != nil {
		printError(err.Error(), "Run `mongoquery list` to see configured targets")
		return err
	}
	defer done()

	cmd := bson.D{{Key: "find", Value: t.collection}, {Key: "filter", Value: filter}, {Key: "limit", Value: int64(*limit)}}
	if *skip > 0 {
		cmd = append(cmd, bson.E{Key: "skip", Value: *skip})
	}
	if len(proj) > 0 {
		cmd = append(cmd, bson.E{Key: "projection", Value: proj})
	}
	if len(sortDoc) > 0 {
		cmd = append(cmd, bson.E{Key: "sort", Value: sortDoc})
	}
	if q.explain {
		return c.explainOnly(ctx, "find", t, cmd, *format, q)
	}
	if !q.allowScan {
		sample := len(filter) == 0 && len(sortDoc) == 0 && *skip <= sampleDocs && *limit <= sampleDocs
		if !sample {
			if err := c.checkScan(ctx, cmd); err != nil {
				printError(failure("find", err, q.timeout), failureHelp(err, ""))
				return err
			}
		}
		if *count {
			if err := c.checkScan(ctx, countCommand(t.collection, filter)); err != nil {
				printError(failure("count", err, q.timeout), "Omit --count to retrieve documents without an exact total")
				return err
			}
		}
	}

	cursor, err := c.runCursor(ctx, cmd)
	if err != nil {
		printError(failure("find", err, q.timeout), failureHelp(err, "Verify collection name with `mongoquery collections`"))
		return err
	}
	defer cursor.Close(ctx)
	docs, err := collectDocuments(ctx, cursor, *limit)
	if err != nil {
		printError(failure("find", err, q.timeout), failureHelp(err, ""))
		return err
	}

	totalI := -1
	if *count {
		total, err := c.count(ctx, t.collection, filter)
		if err != nil {
			printError(failure("count", err, q.timeout), failureHelp(err, "Omit --count to retrieve documents without an exact total"))
			return err
		}
		totalI = int(total)
	}

	truncate := defaultStringTruncate
	if *full {
		truncate = 0
	}
	if *format == "json" {
		if *count {
			selected := selectDocuments(docs, splitCSV(*fields))
			return writeJSON(os.Stdout, bson.D{{Key: "results", Value: selected}, {Key: "total", Value: int64(totalI)}})
		}
		return writeJSONResults(docs, splitCSV(*fields))
	}
	renderResults("results", docs, len(docs), totalI, splitCSV(*fields), truncate)

	if len(docs) == 0 {
		printHelp(
			fmt.Sprintf("0 documents in %s.%s match the filter", c.db.Name(), t.collection),
			"Run `mongoquery collections --env "+t.env+" --service "+t.service+"` to verify the collection",
		)
		return nil
	}
	hints := []string{}
	if totalI < 0 && len(docs) >= *limit {
		hints = append(hints, fmt.Sprintf("Reached --limit %d: more documents may match; raise it, or add --count for the total", *limit))
	}
	if totalI > len(docs) {
		hints = append(hints, fmt.Sprintf("Increase --limit (currently %d) to see more of the %d total", *limit, totalI))
	}
	if !*full {
		hints = append(hints, "Add --full to see untruncated string values")
	}
	hints = append(hints, "Use --fields _id,name,... to narrow output", "Use --sort '{\"createdAt\":-1}' to order results")
	printHelp(hints...)
	return nil
}

func findUsage() {
	o := newOut()
	o.line("usage: mongoquery find --env <env> --service <svc> --collection <c> [flags]")
	o.line("flags:")
	o.line("  --query JSON         filter (default '{}')")
	o.line("  --projection JSON    e.g. '{\"_id\":0,\"email\":1}'")
	o.line("  --sort JSON          e.g. '{\"createdAt\":-1}'")
	o.line("  --limit N            default 20")
	o.line("  --count              include exact total (potentially expensive)")
	o.line("  --skip N             default 0")
	o.line("  --fields a,b,c       restrict displayed top-level fields")
	o.line("  --full               disable string truncation")
	o.line("  --format text|json   output format, default text")
	o.line("  --timeout N          seconds, default 30 (enforced by the server too)")
	o.line("  --explain            show the query plan without running the query")
	o.line("  --allow-scan         run even if it scans a collection over 1 GB")
	o.line("examples:")
	o.line("  mongoquery find --env staging --service orders --collection users --query '{\"email\":\"x@y.com\"}'")
	o.line("  mongoquery find --env production --service billing --collection invoices --sort '{\"createdAt\":-1}' --limit 5")
}

// ---------------- aggregate ----------------

func cmdAggregate(parentCtx context.Context, args []string) error {
	fs := flag.NewFlagSet("aggregate", flag.ContinueOnError)
	var t targetFlags
	registerTarget(fs, &t, true)
	pipeline := fs.String("pipeline", "", "pipeline as MongoDB Extended JSON array (required)")
	limit := fs.Int("limit", 100, "soft cap on returned documents")
	fields := fs.String("fields", "", "comma-separated top-level fields to display")
	full := fs.Bool("full", false, "do not truncate string values")
	format := fs.String("format", "text", "output format: text or canonical Extended JSON (json)")
	var q queryFlags
	registerQuery(fs, &q, 60)
	fs.Usage = func() {
		o := newOut()
		o.line("usage: mongoquery aggregate --env <env> --service <svc> --collection <c> --pipeline JSON [flags]")
		o.line("flags:")
		o.line("  --pipeline JSON   aggregation array (required)")
		o.line("  --limit N         soft cap on results (default 100)")
		o.line("  --fields a,b,c    restrict displayed top-level fields")
		o.line("  --full            disable string truncation")
		o.line("  --format text|json output format, default text")
		o.line("  --timeout N       seconds, default 60 (enforced by the server too)")
		o.line("  --explain         show the query plan without running the query")
		o.line("  --allow-scan      run even if it scans a collection over 1 GB")
		o.line("forbidden stages: $out, $merge")
		o.line("forbidden operators: $where, $function, $accumulator")
		o.line("example:")
		o.line("  mongoquery aggregate --env staging --service orders --collection orders --pipeline '[{\"$match\":{\"status\":\"paid\"}},{\"$group\":{\"_id\":\"$userId\",\"n\":{\"$sum\":1}}}]'")
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateFormat(*format); err != nil {
		return err
	}
	if err := validateBounds(q.timeout, *limit, 0); err != nil {
		printError(err.Error(), "")
		return err
	}
	if err := t.validate(true); err != nil {
		printError(err.Error(), "Run `mongoquery aggregate --help` for flag reference")
		return err
	}
	if strings.TrimSpace(*pipeline) == "" {
		err := fmt.Errorf("missing required flag: --pipeline")
		printError(err.Error(), "Use --pipeline '[]' for an empty pipeline")
		return err
	}
	pipe, err := parseExtJSONArray(*pipeline)
	if err != nil {
		printError(err.Error(), "Pipeline must be a JSON array, e.g. '[{\"$match\":{}}]'")
		return err
	}
	if err := validatePipeline(pipe); err != nil {
		printError(err.Error(), "Remove the forbidden stage/operator and retry")
		return err
	}

	if err := q.applyLimits(); err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	ctx, c, done, err := open(parentCtx, cfg, t, q.timeout)
	if err != nil {
		printError(err.Error(), "Run `mongoquery list` to see configured targets")
		return err
	}
	defer done()

	cmd := aggregateCommand(t.collection, pipe)
	if q.explain {
		return c.explainOnly(ctx, "aggregate", t, cmd, *format, q)
	}
	if !q.allowScan {
		if err := c.checkPipeline(ctx, t.collection, pipe, *limit); err != nil {
			printError(failure("aggregate", err, q.timeout), failureHelp(err, ""))
			return err
		}
	}
	cursor, err := c.runCursor(ctx, cmd)
	if err != nil {
		printError(failure("aggregate", err, q.timeout), failureHelp(err, "Verify pipeline syntax against the MongoDB docs"))
		return err
	}
	defer cursor.Close(ctx)

	docs, err := collectDocuments(ctx, cursor, *limit)
	if err != nil {
		printError(failure("aggregate", err, q.timeout), failureHelp(err, ""))
		return err
	}

	truncate := defaultStringTruncate
	if *full {
		truncate = 0
	}
	if *format == "json" {
		return writeJSONResults(docs, splitCSV(*fields))
	}
	renderResults("results", docs, len(docs), -1, splitCSV(*fields), truncate)
	if len(docs) == 0 {
		printHelp("Pipeline returned 0 documents", "Verify $match clauses and field names")
		return nil
	}
	hints := []string{}
	if len(docs) >= *limit {
		hints = append(hints, fmt.Sprintf("Output capped at --limit %d; raise it for more results", *limit))
	}
	if !*full {
		hints = append(hints, "Add --full to see untruncated string values")
	}
	hints = append(hints, "Use --fields a,b to narrow output")
	printHelp(hints...)
	return nil
}

// ---------------- count ----------------

func cmdCount(parentCtx context.Context, args []string) error {
	fs := flag.NewFlagSet("count", flag.ContinueOnError)
	var t targetFlags
	registerTarget(fs, &t, true)
	query := fs.String("query", "{}", "filter as MongoDB Extended JSON")
	format := fs.String("format", "text", "output format: text or canonical Extended JSON (json)")
	var q queryFlags
	registerQuery(fs, &q, 30)
	fs.Usage = func() {
		o := newOut()
		o.line("usage: mongoquery count --env <env> --service <svc> --collection <c> [--query JSON]")
		o.line("  --timeout N       seconds, default 30 (enforced by the server too)")
		o.line("  --explain         show the query plan without running the query")
		o.line("  --allow-scan      run even if it scans a collection over 1 GB")
		o.line("  --format text|json output format, default text")
		o.line("example:")
		o.line("  mongoquery count --env staging --service orders --collection users --query '{\"active\":true}'")
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateFormat(*format); err != nil {
		return err
	}
	if err := validateBounds(q.timeout, 1, 0); err != nil {
		printError(err.Error(), "")
		return err
	}
	if err := t.validate(true); err != nil {
		printError(err.Error(), "Run `mongoquery count --help` for flag reference")
		return err
	}
	filter, err := parseExtJSONDoc(*query)
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	if err := validateFilter(filter); err != nil {
		printError(err.Error(), "")
		return err
	}
	if err := q.applyLimits(); err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	ctx, c, done, err := open(parentCtx, cfg, t, q.timeout)
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	defer done()
	cmd := countCommand(t.collection, filter)
	if q.explain {
		return c.explainOnly(ctx, "count", t, cmd, *format, q)
	}
	if !q.allowScan {
		if err := c.checkScan(ctx, cmd); err != nil {
			if isScan(err) && len(filter) == 0 {
				return c.estimateCount(ctx, t, *format, q)
			}
			printError(failure("count", err, q.timeout), failureHelp(err, ""))
			return err
		}
	}
	n, err := c.count(ctx, t.collection, filter)
	if err != nil {
		printError(failure("count", err, q.timeout), failureHelp(err, ""))
		return err
	}
	if *format == "json" {
		return writeJSON(os.Stdout, bson.D{{Key: "collection", Value: c.db.Name() + "." + t.collection}, {Key: "matched", Value: n}})
	}
	o := newOut()
	o.line("count:")
	o.line("  collection: %s.%s", c.db.Name(), t.collection)
	o.line("  matched: %d", n)
	return nil
}

// estimateCount answers an unfiltered count of a big collection from its
// metadata. It names the number estimate, never matched, so it can't pass for
// an exact count.
func (c *conn) estimateCount(ctx context.Context, t targetFlags, format string, q queryFlags) error {
	n, err := c.db.Collection(t.collection).EstimatedDocumentCount(ctx)
	if err != nil {
		printError(failure("count", err, q.timeout), failureHelp(err, ""))
		return err
	}
	if format == "json" {
		return writeJSON(os.Stdout, bson.D{{Key: "collection", Value: c.db.Name() + "." + t.collection}, {Key: "estimate", Value: n}})
	}
	o := newOut()
	o.line("count:")
	o.line("  collection: %s.%s", c.db.Name(), t.collection)
	o.line("  estimate: %d", n)
	printHelp("Estimated from metadata: an exact count would scan a collection over 1 GB")
	return nil
}

// ---------------- distinct ----------------

func cmdDistinct(parentCtx context.Context, args []string) error {
	fs := flag.NewFlagSet("distinct", flag.ContinueOnError)
	var t targetFlags
	registerTarget(fs, &t, true)
	field := fs.String("field", "", "field name to compute distinct values for (required)")
	query := fs.String("query", "{}", "filter as MongoDB Extended JSON")
	format := fs.String("format", "text", "output format: text or canonical Extended JSON (json)")
	limit := fs.Int("limit", 100, "max values to display; server still computes all distinct values")
	var q queryFlags
	registerQuery(fs, &q, 30)
	fs.Usage = func() {
		o := newOut()
		o.line("usage: mongoquery distinct --env <env> --service <svc> --collection <c> --field <f> [--query JSON]")
		o.line("flags:")
		o.line("  --limit N         max values displayed, default 100 (not a server-side limit)")
		o.line("  --timeout N       seconds, default 30 (enforced by the server too)")
		o.line("  --explain         show the query plan without running the query")
		o.line("  --allow-scan      run even if it scans a collection over 1 GB")
		o.line("  --format text|json output format, default text")
		o.line("warning: MongoDB computes all distinct values; use a $group/$limit pipeline for high-cardinality fields")
		o.line("example:")
		o.line("  mongoquery distinct --env staging --service orders --collection orders --field status")
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateFormat(*format); err != nil {
		return err
	}
	if err := validateBounds(q.timeout, *limit, 0); err != nil {
		printError(err.Error(), "")
		return err
	}
	if err := t.validate(true); err != nil {
		printError(err.Error(), "Run `mongoquery distinct --help` for flag reference")
		return err
	}
	if *field == "" {
		printError("missing required flag: --field", "Run `mongoquery distinct --help`")
		return fmt.Errorf("missing field")
	}
	filter, err := parseExtJSONDoc(*query)
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	if err := validateFilter(filter); err != nil {
		printError(err.Error(), "")
		return err
	}
	if err := q.applyLimits(); err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	ctx, c, done, err := open(parentCtx, cfg, t, q.timeout)
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	defer done()

	cmd := bson.D{{Key: "distinct", Value: t.collection}, {Key: "key", Value: *field}, {Key: "query", Value: filter}}
	if q.explain {
		return c.explainOnly(ctx, "distinct", t, cmd, *format, q)
	}
	if !q.allowScan {
		if err := c.checkScan(ctx, cmd); err != nil {
			printError(failure("distinct", err, q.timeout), failureHelp(err, ""))
			return err
		}
	}
	res, err := c.run(ctx, cmd)
	if err != nil {
		printError(failure("distinct", err, q.timeout), failureHelp(err, ""))
		return err
	}
	values, ok := get(res, "values").(bson.A)
	if !ok {
		err := fmt.Errorf("distinct failed: the server returned no values")
		printError(err.Error(), "")
		return err
	}
	total := len(values)
	shown := total
	if shown > *limit {
		shown = *limit
	}
	if *format == "json" {
		return writeJSON(os.Stdout, values[:shown])
	}
	o := newOut()
	o.line("distinct[%d of %d total]:", shown, total)
	for i := 0; i < shown; i++ {
		o.line("  - %s", scalar(values[i], 0))
	}
	if total > shown {
		printHelp(fmt.Sprintf("Raise --limit (currently %d) to see all %d values", *limit, total))
	}
	return nil
}

// ---------------- collections ----------------

func cmdCollections(parentCtx context.Context, args []string) error {
	fs := flag.NewFlagSet("collections", flag.ContinueOnError)
	var t targetFlags
	registerTarget(fs, &t, false)
	q := queryFlags{}
	fs.IntVar(&q.timeout, "timeout", 15, "query timeout in seconds, enforced by the server too")
	format := fs.String("format", "text", "output format: text or canonical Extended JSON (json)")
	fs.Usage = func() {
		o := newOut()
		o.line("usage: mongoquery collections --env <env> --service <svc>")
		o.line("  --timeout N       seconds, default 15")
		o.line("  --format text|json output format, default text")
	}
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := validateFormat(*format); err != nil {
		return err
	}
	if err := validateBounds(q.timeout, 1, 0); err != nil {
		printError(err.Error(), "")
		return err
	}
	if err := t.validate(false); err != nil {
		printError(err.Error(), "Run `mongoquery collections --help`")
		return err
	}
	if err := q.applyLimits(); err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	ctx, c, done, err := open(parentCtx, cfg, t, q.timeout)
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	defer done()
	names, err := c.db.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		printError(failure("listCollections", err, q.timeout), "")
		return err
	}
	if *format == "json" {
		if names == nil {
			names = []string{}
		}
		return writeJSON(os.Stdout, names)
	}
	o := newOut()
	o.line("collections[%d] in %s:", len(names), c.db.Name())
	for _, n := range names {
		o.line("  - %s", n)
	}
	if len(names) == 0 {
		printHelp("Database has no collections accessible to this user")
		return nil
	}
	printHelp(fmt.Sprintf("Run `mongoquery find --env %s --service %s --collection <name> --query '{}'` to query one", t.env, t.service))
	return nil
}
