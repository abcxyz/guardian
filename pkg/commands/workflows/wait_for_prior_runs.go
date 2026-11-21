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
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/abcxyz/guardian/internal/metricswrap"
	"github.com/abcxyz/guardian/pkg/commands/entrypoints"
	"github.com/abcxyz/guardian/pkg/git"
	"github.com/abcxyz/guardian/pkg/platform"
	"github.com/abcxyz/guardian/pkg/util"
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

// WaitForPriorRunsCommand blocks until earlier, still active runs of the
// current workflow have completed.
//
// GitHub Actions concurrency groups only hold a single pending run. When more
// runs are queued, the pending run is cancelled and replaced by the newest
// one. That is unsafe for Guardian apply, because every run applies the plan
// for one specific commit. This command lets the apply workflow serialize its
// runs in FIFO order without a concurrency group, so no run is dropped.
//
// When the entrypoints of the current run are given, the command only waits
// for earlier runs that apply at least one of the same entrypoints, so runs
// for unrelated entrypoints proceed in parallel.
type WaitForPriorRunsCommand struct {
	cli.BaseCommand

	platformConfig platform.Config

	flagDir          string
	flagEntrypoints  string
	flagPollInterval time.Duration
	flagTimeout      time.Duration

	platformClient platform.Platform

	// commitEntrypoints returns the entrypoints changed by the commit with the
	// given SHA, as paths relative to the working directory. It is overridden
	// in tests.
	commitEntrypoints func(ctx context.Context, sha string) ([]string, error)

	// sleep waits for the given duration or until the context is done. It is
	// overridden in tests.
	sleep func(ctx context.Context, d time.Duration) error

	// entrypointsCache caches the result of commitEntrypoints by commit SHA.
	entrypointsCache map[string][]string
}

// priorRun is an earlier active run that the current run must wait for.
type priorRun struct {
	run *platform.WorkflowRun
	// overlap is the set of entrypoints applied by both runs. It is empty when
	// all earlier runs are waited for, or when the entrypoints of the earlier
	// run could not be determined.
	overlap []string
	// unknownErr is set when the entrypoints of the earlier run could not be
	// determined.
	unknownErr error
}

func (c *WaitForPriorRunsCommand) Desc() string {
	return `Wait for earlier runs of the current workflow to complete`
}

func (c *WaitForPriorRunsCommand) Help() string {
	return `
Usage: {{ COMMAND }} [options]

	Wait until earlier runs of the current workflow that have not completed yet
	(queued, waiting, in progress, etc.) finish. Runs are ordered by the time
	their current attempt started. Use this, instead of a static concurrency
	group, to run one at a time in FIFO order without GitHub dropping pending
	runs.

	If -entrypoints is set, only earlier runs that change at least one of the
	same entrypoints are waited for. The entrypoints of an earlier run are
	detected from the changes in its commit, the same way the apply workflow
	detects them, which requires the git history for that commit.

	The token must have "actions: read" permission.
`
}

func (c *WaitForPriorRunsCommand) Flags() *cli.FlagSet {
	set := c.NewFlagSet()

	c.platformConfig.RegisterFlags(set)

	f := set.NewSection("COMMAND OPTIONS")

	f.StringVar(&cli.StringVar{
		Name:    "entrypoints",
		Target:  &c.flagEntrypoints,
		Example: `["terraform/project1"]`,
		Usage: "The entrypoints applied by the current run, as a JSON array string or a path to a file " +
			"containing the JSON array. If set, only earlier runs with overlapping entrypoints are waited for. " +
			"If not set, all earlier runs are waited for.",
	})

	f.StringVar(&cli.StringVar{
		Name:    "dir",
		Target:  &c.flagDir,
		Example: "./terraform",
		Usage:   "The root directory to search for entrypoint directories of earlier runs. Defaults to the current working directory. Only used with -entrypoints.",
	})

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
// workflow that the current run must wait for.
func (c *WaitForPriorRunsCommand) Process(ctx context.Context) error {
	logger := logging.FromContext(ctx)

	if c.sleep == nil {
		c.sleep = sleepCtx
	}
	if c.commitEntrypoints == nil {
		c.commitEntrypoints = c.detectCommitEntrypoints
	}

	// nil means wait for all earlier runs.
	var mine map[string]struct{}
	if c.flagEntrypoints != "" {
		list, err := readEntrypoints(c.flagEntrypoints)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			c.Outf("No entrypoints to apply, not waiting for earlier runs")
			return nil
		}
		mine = make(map[string]struct{}, len(list))
		for _, e := range list {
			mine[normalizeEntrypoint(e)] = struct{}{}
		}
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
		"started_at", current.StartedAt,
		"entrypoints", sortedKeys(mine))

	if c.flagTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.flagTimeout)
		defer cancel()
	}

	var consecutiveErrs int
	var lastBlockerID int64
	for {
		blocker, err := c.findPriorRun(ctx, current, mine)
		switch {
		case err != nil:
			consecutiveErrs++
			if consecutiveErrs >= maxConsecutiveErrors {
				return fmt.Errorf("failed to check for prior workflow runs after %d attempts: %w", consecutiveErrs, err)
			}
			c.Errf("warning: failed to check for prior workflow runs (attempt %d of %d): %v", consecutiveErrs, maxConsecutiveErrors, err)
		case blocker == nil:
			if mine == nil {
				c.Outf("No earlier active runs found, continuing")
			} else {
				c.Outf("No earlier active runs for the same entrypoints found, continuing")
			}
			return nil
		default:
			consecutiveErrs = 0
			if blocker.run.ID != lastBlockerID {
				c.Outf("%s", blocker.message())
				lastBlockerID = blocker.run.ID
			}
		}

		if err := c.sleep(ctx, c.flagPollInterval); err != nil {
			return fmt.Errorf("stopped waiting for earlier workflow runs: %w", err)
		}
	}
}

func (p *priorRun) message() string {
	r := p.run
	switch {
	case p.unknownErr != nil:
		return fmt.Sprintf("Waiting for earlier run #%d (status: %s) to complete, failed to determine its entrypoints (%v): %s",
			r.RunNumber, r.Status, p.unknownErr, r.URL)
	case len(p.overlap) > 0:
		return fmt.Sprintf("Waiting for earlier run #%d (status: %s) to complete, it also applies %s: %s",
			r.RunNumber, r.Status, strings.Join(p.overlap, ", "), r.URL)
	default:
		return fmt.Sprintf("Waiting for earlier run #%d (status: %s) to complete: %s", r.RunNumber, r.Status, r.URL)
	}
}

// findPriorRun returns the earliest active run of the same workflow that
// started before the current run and that the current run must wait for, or
// nil when there is none. When mine is nil every earlier run must be waited
// for, otherwise only runs that apply at least one of the same entrypoints.
// Querying stops at the first status that has a blocking run.
func (c *WaitForPriorRunsCommand) findPriorRun(ctx context.Context, current *platform.WorkflowRun, mine map[string]struct{}) (*priorRun, error) {
	for _, status := range activeWorkflowRunStatuses {
		runs, err := c.platformClient.ListWorkflowRuns(ctx, current.WorkflowID, status)
		if err != nil {
			return nil, fmt.Errorf("failed to list %s runs for workflow [%d]: %w", status, current.WorkflowID, err)
		}

		earlier := make([]*platform.WorkflowRun, 0, len(runs))
		for _, r := range runs {
			if r.ID != current.ID && runBefore(r, current) {
				earlier = append(earlier, r)
			}
		}
		slices.SortFunc(earlier, func(a, b *platform.WorkflowRun) int {
			if runBefore(a, b) {
				return -1
			}
			return 1
		})

		for _, r := range earlier {
			if mine == nil {
				return &priorRun{run: r}, nil
			}

			theirs, err := c.cachedCommitEntrypoints(ctx, r.HeadSHA)
			if err != nil {
				// Be conservative: if we cannot tell which entrypoints the
				// earlier run applies, wait for it.
				return &priorRun{run: r, unknownErr: err}, nil
			}

			var overlap []string
			for _, e := range theirs {
				if _, ok := mine[normalizeEntrypoint(e)]; ok {
					overlap = append(overlap, normalizeEntrypoint(e))
				}
			}
			if len(overlap) > 0 {
				slices.Sort(overlap)
				return &priorRun{run: r, overlap: slices.Compact(overlap)}, nil
			}
		}
	}
	return nil, nil
}

// cachedCommitEntrypoints returns the entrypoints changed by a commit, caching
// successful results since they do not change between polls.
func (c *WaitForPriorRunsCommand) cachedCommitEntrypoints(ctx context.Context, sha string) ([]string, error) {
	if sha == "" {
		return nil, fmt.Errorf("workflow run has no head sha")
	}
	if v, ok := c.entrypointsCache[sha]; ok {
		return v, nil
	}

	v, err := c.commitEntrypoints(ctx, sha)
	if err != nil {
		return nil, err
	}

	if c.entrypointsCache == nil {
		c.entrypointsCache = make(map[string][]string)
	}
	c.entrypointsCache[sha] = v
	return v, nil
}

// detectCommitEntrypoints detects the entrypoints changed by a commit the same
// way the apply workflow does (diffing the commit against its parent), and
// returns them relative to the working directory.
func (c *WaitForPriorRunsCommand) detectCommitEntrypoints(ctx context.Context, sha string) ([]string, error) {
	cwd, err := c.WorkingDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get current working directory: %w", err)
	}

	dir := c.flagDir
	if dir == "" {
		dir = cwd
	}
	dirAbs, err := util.PathEvalAbs(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to find absolute path for directory: %w", err)
	}

	abs, err := entrypoints.DetectChanges(ctx, git.NewGitClient(dirAbs), dirAbs, sha+"~1", sha, nil, true)
	if err != nil {
		return nil, fmt.Errorf("failed to detect entrypoints for commit %s: %w", sha, err)
	}

	out := make([]string, 0, len(abs))
	for _, d := range abs {
		childPath, err := util.ChildPath(cwd, d)
		if err != nil {
			return nil, fmt.Errorf("failed to get child path for [%s]: %w", d, err)
		}
		out = append(out, childPath)
	}
	return out, nil
}

// readEntrypoints parses a JSON array of entrypoints, given either directly or
// as a path to a file containing it.
func readEntrypoints(value string) ([]string, error) {
	data := []byte(value)
	if _, err := os.Stat(value); err == nil {
		data, err = os.ReadFile(value)
		if err != nil {
			return nil, fmt.Errorf("failed to read entrypoints file [%s]: %w", value, err)
		}
	}

	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("failed to parse entrypoints JSON: %w", err)
	}
	return list, nil
}

func normalizeEntrypoint(e string) string {
	return filepath.ToSlash(filepath.Clean(e))
}

func sortedKeys(m map[string]struct{}) []string {
	if m == nil {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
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
