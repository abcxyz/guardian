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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/abcxyz/guardian/pkg/github"
	"github.com/abcxyz/guardian/pkg/platform"
	"github.com/abcxyz/pkg/logging"
	"github.com/abcxyz/pkg/testutil"
)

func TestWaitForPriorRunsCommandFlags(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		args []string
		err  string
	}{
		{
			name: "defaults",
		},
		{
			name: "valid",
			args: []string{"-poll-interval", "5s", "-timeout", "1h"},
		},
		{
			name: "invalid_poll_interval",
			args: []string{"-poll-interval", "0s"},
			err:  "invalid flag: poll-interval must be greater than 0",
		},
		{
			name: "invalid_timeout",
			args: []string{"-timeout", "-1s"},
			err:  "invalid flag: timeout cannot be negative",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := &WaitForPriorRunsCommand{}
			f := c.Flags()
			err := f.Parse(tc.args)
			if diff := testutil.DiffErrString(err, tc.err); diff != "" {
				t.Error(diff)
			}
		})
	}
}

func TestWaitForPriorRunsCommandProcess(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 9, 14, 16, 0, 0, 0, time.UTC)
	const workflowID = int64(77)

	current := &platform.WorkflowRun{ID: 300, WorkflowID: workflowID, RunNumber: 30, Status: "in_progress", URL: "url_300", StartedAt: base}
	earlierInProgress := &platform.WorkflowRun{ID: 200, WorkflowID: workflowID, RunNumber: 20, Status: "in_progress", URL: "url_200", StartedAt: base.Add(-2 * time.Minute)}
	earlierQueued := &platform.WorkflowRun{ID: 250, WorkflowID: workflowID, RunNumber: 25, Status: "queued", URL: "url_250", StartedAt: base.Add(-1 * time.Minute)}
	later := &platform.WorkflowRun{ID: 400, WorkflowID: workflowID, RunNumber: 40, Status: "queued", URL: "url_400", StartedAt: base.Add(1 * time.Minute)}
	// A re-run of an older run number that was started after the current run.
	laterRerun := &platform.WorkflowRun{ID: 100, WorkflowID: workflowID, RunNumber: 10, RunAttempt: 2, Status: "in_progress", URL: "url_100", StartedAt: base.Add(30 * time.Second)}
	// Same start time as the current run, but a lower ID, so it goes first.
	sameTimeLowerID := &platform.WorkflowRun{ID: 299, WorkflowID: workflowID, RunNumber: 29, Status: "queued", URL: "url_299", StartedAt: base}

	// byStatus returns a ListWorkflowRuns function that returns the given runs
	// for their status.
	byStatus := func(runs ...*platform.WorkflowRun) func(int, int64, string) ([]*platform.WorkflowRun, error) {
		return func(_ int, _ int64, status string) ([]*platform.WorkflowRun, error) {
			var out []*platform.WorkflowRun
			for _, r := range runs {
				if r.Status == status {
					out = append(out, r)
				}
			}
			return out, nil
		}
	}

	listReq := func(status string) *platform.Request {
		return &platform.Request{Name: "ListWorkflowRuns", Params: []any{workflowID, status}}
	}
	getReq := &platform.Request{Name: "GetWorkflowRun", Params: []any{int64(300)}}
	allClearReqs := []*platform.Request{
		listReq("in_progress"),
		listReq("queued"),
		listReq("waiting"),
		listReq("pending"),
		listReq("requested"),
	}

	cases := []struct {
		name                 string
		runID                int64
		timeout              time.Duration
		getWorkflowRunResp   *platform.WorkflowRun
		getWorkflowRunErr    error
		listWorkflowRunsFunc func(call int, workflowID int64, status string) ([]*platform.WorkflowRun, error)
		expSleeps            int
		expStdout            []string
		expStderr            []string
		expReqs              []*platform.Request
		err                  string
	}{
		{
			name:                 "no_other_runs",
			runID:                300,
			getWorkflowRunResp:   current,
			listWorkflowRunsFunc: byStatus(current),
			expStdout:            []string{"No earlier active runs found, continuing"},
			expReqs:              append([]*platform.Request{getReq}, allClearReqs...),
		},
		{
			name:                 "ignores_later_runs_and_later_reruns",
			runID:                300,
			getWorkflowRunResp:   current,
			listWorkflowRunsFunc: byStatus(current, later, laterRerun),
			expStdout:            []string{"No earlier active runs found, continuing"},
			expReqs:              append([]*platform.Request{getReq}, allClearReqs...),
		},
		{
			name:               "waits_for_earlier_runs_in_order",
			runID:              300,
			getWorkflowRunResp: current,
			listWorkflowRunsFunc: func(call int, workflowID int64, status string) ([]*platform.WorkflowRun, error) {
				switch {
				case call == 0:
					// Poll 1: both earlier runs are active.
					return byStatus(current, earlierInProgress, earlierQueued, later)(call, workflowID, status)
				case call == 1:
					// Poll 2: the in progress run finished, the queued run started.
					running := *earlierQueued
					running.Status = "in_progress"
					return byStatus(current, &running, later)(call, workflowID, status)
				default:
					// Poll 3: all earlier runs are done.
					return byStatus(current, later)(call, workflowID, status)
				}
			},
			expSleeps: 2,
			expStdout: []string{
				"Waiting for earlier run #20 (status: in_progress) to complete: url_200",
				"Waiting for earlier run #25 (status: in_progress) to complete: url_250",
				"No earlier active runs found, continuing",
			},
			expReqs: append([]*platform.Request{
				getReq,
				listReq("in_progress"),
				listReq("in_progress"),
			}, allClearReqs...),
		},
		{
			name:               "waits_for_queued_run",
			runID:              300,
			getWorkflowRunResp: current,
			listWorkflowRunsFunc: func(call int, workflowID int64, status string) ([]*platform.WorkflowRun, error) {
				if call < 2 {
					return byStatus(current, earlierQueued)(call, workflowID, status)
				}
				return byStatus(current)(call, workflowID, status)
			},
			expSleeps: 1,
			expStdout: []string{
				"Waiting for earlier run #25 (status: queued) to complete: url_250",
				"No earlier active runs found, continuing",
			},
			expReqs: append([]*platform.Request{
				getReq,
				listReq("in_progress"),
				listReq("queued"),
			}, allClearReqs...),
		},
		{
			name:               "same_start_time_uses_id_tie_breaker",
			runID:              300,
			getWorkflowRunResp: current,
			listWorkflowRunsFunc: func(call int, workflowID int64, status string) ([]*platform.WorkflowRun, error) {
				if call < 2 {
					return byStatus(current, sameTimeLowerID)(call, workflowID, status)
				}
				return byStatus(current)(call, workflowID, status)
			},
			expSleeps: 1,
			expStdout: []string{
				"Waiting for earlier run #29 (status: queued) to complete: url_299",
				"No earlier active runs found, continuing",
			},
			expReqs: append([]*platform.Request{
				getReq,
				listReq("in_progress"),
				listReq("queued"),
			}, allClearReqs...),
		},
		{
			name:               "tolerates_transient_list_errors",
			runID:              300,
			getWorkflowRunResp: current,
			listWorkflowRunsFunc: func(call int, workflowID int64, status string) ([]*platform.WorkflowRun, error) {
				if call == 0 {
					return nil, fmt.Errorf("rate limited")
				}
				return byStatus(current)(call, workflowID, status)
			},
			expSleeps: 1,
			expStdout: []string{"No earlier active runs found, continuing"},
			expStderr: []string{"warning: failed to check for prior workflow runs (attempt 1 of 10): failed to list in_progress runs for workflow [77]: rate limited"},
			expReqs: append([]*platform.Request{
				getReq,
				listReq("in_progress"),
			}, allClearReqs...),
		},
		{
			name:               "fails_after_consecutive_list_errors",
			runID:              300,
			getWorkflowRunResp: current,
			listWorkflowRunsFunc: func(call int, workflowID int64, status string) ([]*platform.WorkflowRun, error) {
				return nil, fmt.Errorf("rate limited")
			},
			expSleeps: maxConsecutiveErrors - 1,
			err:       "failed to check for prior workflow runs after 10 attempts",
		},
		{
			name:  "missing_run_id",
			runID: 0,
			err:   "github run id is required",
		},
		{
			name:              "get_workflow_run_error",
			runID:             300,
			getWorkflowRunErr: fmt.Errorf("not found"),
			expReqs:           []*platform.Request{getReq},
			err:               "failed to get current workflow run [300]: not found",
		},
		{
			name:    "get_workflow_run_nil",
			runID:   300,
			expReqs: []*platform.Request{getReq},
			err:     "current workflow run [300] not found",
		},
		{
			name:                 "timeout",
			runID:                300,
			timeout:              time.Nanosecond,
			getWorkflowRunResp:   current,
			listWorkflowRunsFunc: byStatus(current, earlierInProgress),
			err:                  "stopped waiting for earlier workflow runs: context deadline exceeded",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := logging.WithLogger(t.Context(), logging.TestLogger(t))

			platformClient := &platform.MockPlatform{
				GetWorkflowRunResp:   tc.getWorkflowRunResp,
				GetWorkflowRunErr:    tc.getWorkflowRunErr,
				ListWorkflowRunsFunc: tc.listWorkflowRunsFunc,
			}

			var sleeps int
			c := &WaitForPriorRunsCommand{
				platformConfig: platform.Config{
					GitHub: github.Config{
						GitHubRunID: tc.runID,
					},
				},
				flagPollInterval: time.Second,
				flagTimeout:      tc.timeout,
				platformClient:   platformClient,
				sleep: func(ctx context.Context, d time.Duration) error {
					if tc.timeout > 0 {
						// Simulate the wait reaching the timeout.
						<-ctx.Done()
						return ctx.Err() //nolint:wrapcheck // Want passthrough
					}
					sleeps++
					return nil
				},
			}

			_, stdout, stderr := c.Pipe()

			err := c.Process(ctx)
			if diff := testutil.DiffErrString(err, tc.err); diff != "" {
				t.Fatal(diff)
			}

			if got, want := sleeps, tc.expSleeps; got != want {
				t.Errorf("expected %d sleeps, got %d", want, got)
			}

			for _, want := range tc.expStdout {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("expected stdout to contain %q, got:\n%s", want, stdout.String())
				}
			}
			if len(tc.expStdout) > 0 {
				if got, want := strings.Count(stdout.String(), "\n"), len(tc.expStdout); got != want {
					t.Errorf("expected %d stdout lines, got %d:\n%s", want, got, stdout.String())
				}
			}

			for _, want := range tc.expStderr {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("expected stderr to contain %q, got:\n%s", want, stderr.String())
				}
			}

			if tc.expReqs != nil {
				if diff := cmp.Diff(tc.expReqs, platformClient.Reqs); diff != "" {
					t.Errorf("platform requests diff (-want, +got):\n%s", diff)
				}
			}
		})
	}
}

func TestRunBefore(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 9, 14, 16, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		a    *platform.WorkflowRun
		b    *platform.WorkflowRun
		want bool
	}{
		{
			name: "earlier_start",
			a:    &platform.WorkflowRun{ID: 2, StartedAt: base},
			b:    &platform.WorkflowRun{ID: 1, StartedAt: base.Add(time.Second)},
			want: true,
		},
		{
			name: "later_start",
			a:    &platform.WorkflowRun{ID: 1, StartedAt: base.Add(time.Second)},
			b:    &platform.WorkflowRun{ID: 2, StartedAt: base},
			want: false,
		},
		{
			name: "same_start_lower_id",
			a:    &platform.WorkflowRun{ID: 1, StartedAt: base},
			b:    &platform.WorkflowRun{ID: 2, StartedAt: base},
			want: true,
		},
		{
			name: "same_start_higher_id",
			a:    &platform.WorkflowRun{ID: 2, StartedAt: base},
			b:    &platform.WorkflowRun{ID: 1, StartedAt: base},
			want: false,
		},
		{
			name: "same_run",
			a:    &platform.WorkflowRun{ID: 1, StartedAt: base},
			b:    &platform.WorkflowRun{ID: 1, StartedAt: base},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := runBefore(tc.a, tc.b); got != tc.want {
				t.Errorf("runBefore() = %t, want %t", got, tc.want)
			}
		})
	}
}
