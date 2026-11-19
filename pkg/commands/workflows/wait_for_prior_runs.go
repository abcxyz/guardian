// Copyright 2026 The Authors (see AUTHORS file)
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package workflows

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/abcxyz/guardian/internal/metricswrap"
	"github.com/abcxyz/guardian/pkg/platform"
	"github.com/abcxyz/pkg/cli"
	"github.com/abcxyz/pkg/logging"
)

var _ cli.Command = (*WaitForPriorRunsCommand)(nil)

// activeWorkflowRunStatuses are the GitHub workflow run statuses that indicate
// a run has not yet completed. The order matters: the most likely blocking
// status is queried first so that, while waiting, a single API request per
// poll is usually enough.
var activeWorkflowRunStatuses = []string{
	"in_progress",
	"queued",
	"waiting",
	"pending",
	"requested",
}

// maxConsecutiveErrors is the number of consecutive failed polls tolerated
// before giving up.
const maxConsecutiveErrors = 10

// WaitForPriorRunsCommand blocks until every earlier, still active run of the
// current workflow has completed.
//
// GitHub Actions concurrency groups only hold a single pending run. When more
// runs are queued, the pending run is cancelled and replaced by the newest
// one. That is unsafe for Guardian apply, because every run applies the plan
// for one specific commit. This command lets the apply workflow serialize its
// runs in FIFO order without a concurrency group, so no run is dropped.
type WaitForPriorRunsCommand struct {
	cli.BaseCommand

	platformConfig platform.Config

	flagPollInterval time.Duration
	flagTimeout      time.Duration

	platformClient platform.Platform

	// sleep waits for the given duration or until the context is done. It is
	// overridden in tests.
	sleep func(ctx context.Context, d time.Duration) error
}

func (c *WaitForPriorRunsCommand) Desc() string {
	return `Wait for earlier runs of the current workflow to complete`
}

func (c *WaitForPriorRunsCommand) Help() string {
	return `
Usage: {{ COMMAND }} [options]

	Wait until every earlier run of the current workflow that has not completed
	yet (queued, waiting, in progress, etc.) finishes. Runs are ordered by the
	time their current attempt started. Use this as the first job of a
	workflow, instead of a static concurrency group, to run one at a time in
	FIFO order without GitHub dropping pending runs.

	The token must have "actions: read" permission.
`
}

func (c *WaitForPriorRunsCommand) Flags() *cli.FlagSet {
	set := c.NewFlagSet()

	c.platformConfig.RegisterFlags(set)

	f := set.NewSection("COMMAND OPTIONS")

	f.DurationVar(&cli.DurationVar{
		Name:    "poll-interval",
		Target:  &c.flagPollInterval,
		Default: 30 * time.Second,
		Example: "30s",
		Usage:   "How often to check whether earlier runs have completed.",
	})

	f.DurationVar(&cli.DurationVar{
		Name:    "timeout",
		Target:  &c.flagTimeout,
		Default: 0,
		Example: "5h",
		Usage:   "The maximum time to wait for earlier runs. A value of 0 waits until the job times out.",
	})

	set.AfterParse(func(existingErr error) (merr error) {
		if c.flagPollInterval <= 0 {
			merr = errors.Join(merr, fmt.Errorf("invalid flag: poll-interval must be greater than 0"))
		}
		if c.flagTimeout < 0 {
			merr = errors.Join(merr, fmt.Errorf("invalid flag: timeout cannot be negative"))
		}
		return merr
	})

	return set
}

func (c *WaitForPriorRunsCommand) Run(ctx context.Context, args []string) error {
	metricswrap.WriteMetric(ctx, "command_workflows_wait_for_prior_runs", 1)

	f := c.Flags()
	if err := f.Parse(args); err != nil {
		return fmt.Errorf("failed to parse flags: %w", err)
	}

	parsedArgs := f.Args()
	if len(parsedArgs) > 0 {
		return flag.ErrHelp
	}

	if c.platformConfig.Type != platform.TypeGitHub {
		return fmt.Errorf("wait-for-prior-runs is only supported on the %q platform, got %q", platform.TypeGitHub, c.platformConfig.Type)
	}

	p, err := platform.NewPlatform(ctx, &c.platformConfig)
	if err != nil {
		return fmt.Errorf("failed to create platform: %w", err)
	}
	c.platformClient = p

	return c.Process(ctx)
}

// Process waits until there are no earlier active runs of the current
// workflow.
func (c *WaitForPriorRunsCommand) Process(ctx context.Context) error {
	logger := logging.FromContext(ctx)

	if c.sleep == nil {
		c.sleep = sleepCtx
	}

	runID := c.platformConfig.GitHub.GitHubRunID
	if runID <= 0 {
		return fmt.Errorf("github run id is required")
	}

	current, err := c.platformClient.GetWorkflowRun(ctx, runID)
	if err != nil {
		return fmt.Errorf("failed to get current workflow run [%d]: %w", runID, err)
	}
	if current == nil {
		return fmt.Errorf("current workflow run [%d] not found", runID)
	}

	logger.DebugContext(ctx, "current workflow run",
		"run_id", current.ID,
		"workflow_id", current.WorkflowID,
		"run_number", current.RunNumber,
		"run_attempt", current.RunAttempt,
		"started_at", current.StartedAt)

	if c.flagTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.flagTimeout)
		defer cancel()
	}

	var consecutiveErrs int
	var lastBlockerID int64
	for {
		blocker, err := c.findPriorActiveRun(ctx, current)
		switch {
		case err != nil:
			consecutiveErrs++
			if consecutiveErrs >= maxConsecutiveErrors {
				return fmt.Errorf("failed to check for prior workflow runs after %d attempts: %w", consecutiveErrs, err)
			}
			c.Errf("warning: failed to check for prior workflow runs (attempt %d of %d): %v", consecutiveErrs, maxConsecutiveErrors, err)
		case blocker == nil:
			c.Outf("No earlier active runs found, continuing")
			return nil
		default:
			consecutiveErrs = 0
			if blocker.ID != lastBlockerID {
				c.Outf("Waiting for earlier run #%d (status: %s) to complete: %s", blocker.RunNumber, blocker.Status, blocker.URL)
				lastBlockerID = blocker.ID
			}
		}

		if err := c.sleep(ctx, c.flagPollInterval); err != nil {
			return fmt.Errorf("stopped waiting for earlier workflow runs: %w", err)
		}
	}
}

// findPriorActiveRun returns the earliest active run of the same workflow that
// started before the current run, or nil when there is none. Querying stops at
// the first status that has a blocking run.
func (c *WaitForPriorRunsCommand) findPriorActiveRun(ctx context.Context, current *platform.WorkflowRun) (*platform.WorkflowRun, error) {
	for _, status := range activeWorkflowRunStatuses {
		runs, err := c.platformClient.ListWorkflowRuns(ctx, current.WorkflowID, status)
		if err != nil {
			return nil, fmt.Errorf("failed to list %s runs for workflow [%d]: %w", status, current.WorkflowID, err)
		}

		var earliest *platform.WorkflowRun
		for _, r := range runs {
			if r.ID == current.ID || !runBefore(r, current) {
				continue
			}
			if earliest == nil || runBefore(r, earliest) {
				earliest = r
			}
		}
		if earliest != nil {
			return earliest, nil
		}
	}
	return nil, nil
}

// runBefore reports whether run a is ordered before run b. Runs are ordered by
// the start time of their current attempt, with the run ID as a tie breaker so
// that every pair of runs has a strict order and runs can never wait on each
// other.
func runBefore(a, b *platform.WorkflowRun) bool {
	if !a.StartedAt.Equal(b.StartedAt) {
		return a.StartedAt.Before(b.StartedAt)
	}
	return a.ID < b.ID
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err() //nolint:wrapcheck // Want passthrough
	case <-t.C:
		return nil
	}
}
