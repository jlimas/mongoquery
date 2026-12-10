package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"
)

// limits are set through the environment by whoever runs mongoquery on behalf
// of someone else (a wrapper, an SSH forced command, an agent's tool runner).
// The caller only controls the flags, so it can't lift them.
type limits struct {
	maxTimeout     int  // MONGOQUERY_MAX_TIMEOUT, seconds; 0 is no cap
	allowScan      bool // MONGOQUERY_ALLOW_SCAN; false refuses --allow-scan
	exitWithParent bool // MONGOQUERY_EXIT_WITH_PARENT
}

// loadLimits fails on a value it can't read, rather than run without the limit.
func loadLimits() (limits, error) {
	l := limits{allowScan: true}
	if v := os.Getenv("MONGOQUERY_MAX_TIMEOUT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return l, fmt.Errorf("MONGOQUERY_MAX_TIMEOUT must be a positive number of seconds, got %q", v)
		}
		l.maxTimeout = n
	}
	for name, dst := range map[string]*bool{
		"MONGOQUERY_ALLOW_SCAN":       &l.allowScan,
		"MONGOQUERY_EXIT_WITH_PARENT": &l.exitWithParent,
	} {
		if v := os.Getenv(name); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return l, fmt.Errorf("%s must be true or false, got %q", name, v)
			}
			*dst = b
		}
	}
	return l, nil
}

// queryFlags are the flags that bound a query's cost.
type queryFlags struct {
	timeout   int
	allowScan bool
	explain   bool
}

func registerQuery(fs *flag.FlagSet, q *queryFlags, timeout int) {
	fs.IntVar(&q.timeout, "timeout", timeout, "query timeout in seconds, enforced by the server too")
	fs.BoolVar(&q.allowScan, "allow-scan", false, "run even if it scans a collection over 1 GB")
	fs.BoolVar(&q.explain, "explain", false, "show the query plan without running the query")
}

// applyLimits enforces the environment's limits on the parsed flags.
func (q *queryFlags) applyLimits() error {
	l, err := loadLimits()
	if err != nil {
		printError(err.Error(), "")
		return err
	}
	if q.allowScan && !l.allowScan {
		err := fmt.Errorf("--allow-scan is disabled here (MONGOQUERY_ALLOW_SCAN)")
		printError(err.Error(), narrowHelp)
		return err
	}
	if l.maxTimeout > 0 && q.timeout > l.maxTimeout {
		fmt.Fprintf(os.Stderr, "note: --timeout lowered from %d to %d s (MONGOQUERY_MAX_TIMEOUT)\n", q.timeout, l.maxTimeout)
		q.timeout = l.maxTimeout
	}
	return nil
}

// watchParent cancels once the parent process is gone, for callers whose
// disconnect doesn't reach this process as a signal.
func watchParent(ctx context.Context, cancel context.CancelFunc, parent int) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if os.Getppid() != parent {
				cancel()
				return
			}
		}
	}
}
