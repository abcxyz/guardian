// Copyright 2023 The Authors (see AUTHORS file)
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

package platform

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-github/v53/github"
	"github.com/shurcooL/githubv4"

	gh "github.com/abcxyz/guardian/pkg/github"
)

type roundTripperFunc func(req *http.Request) *http.Response

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req), nil
}

func TestGitHub_GetUserTeamMemberships(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		username     string
		mockResponse []string
		want         []string
		wantErr      string
	}{
		{
			name:     "success_single_page",
			username: "testuser",
			mockResponse: []string{
				`{
					"data": {
						"organization": {
							"teams": {
								"nodes": [
									{
										"name": "team1",
										"members": {
											"nodes": [
												{
													"login": "testuser"
												}
											]
										}
									}
								],
								"pageInfo": {
									"hasNextPage": false,
									"endCursor": "cursor1"
								}
							}
						}
					}
				}`,
			},
			want: []string{"team1"},
		},
		{
			name:     "success_multi_page",
			username: "testuser",
			mockResponse: []string{
				`{
					"data": {
						"organization": {
							"teams": {
								"nodes": [
									{
										"name": "team1",
										"members": {
											"nodes": [
												{
													"login": "testuser"
												}
											]
										}
									}
								],
								"pageInfo": {
									"hasNextPage": true,
									"endCursor": "cursor1"
								}
							}
						}
					}
				}`,
				`{
					"data": {
						"organization": {
							"teams": {
								"nodes": [
									{
										"name": "team2",
										"members": {
											"nodes": [
												{
													"login": "testuser"
												}
											]
										}
									}
								],
								"pageInfo": {
									"hasNextPage": false,
									"endCursor": "cursor2"
								}
							}
						}
					}
				}`,
			},
			want: []string{"team1", "team2"},
		},
		{
			name:     "no_username",
			username: "",
			wantErr:  "username is required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var reqCount int
			client := githubv4.NewClient(&http.Client{
				Transport: roundTripperFunc(func(req *http.Request) *http.Response {
					if reqCount >= len(tc.mockResponse) {
						return &http.Response{
							StatusCode: http.StatusInternalServerError,
							Body:       io.NopCloser(strings.NewReader(`{"errors":[{"message":"unexpected request"}]}`)),
						}
					}
					resp := tc.mockResponse[reqCount]
					reqCount++
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(resp)),
					}
				}),
			})

			g := &GitHub{
				cfg: &gh.Config{
					GitHubOwner: "abcxyz",
				},
				graphqlClient: client,
			}

			got, err := g.GetUserTeamMemberships(t.Context(), tc.username)
			if err != nil {
				if tc.wantErr == "" {
					t.Fatalf("unexpected error: %v", err)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err mismatch got: %v, want to contain: %s", err, tc.wantErr)
				}
			} else if tc.wantErr != "" {
				t.Fatalf("expected error containing %q, got none", tc.wantErr)
			}

			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("got mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func newTestGitHubRESTClient(t *testing.T, handler func(req *http.Request) (int, http.Header, string)) *github.Client {
	t.Helper()

	client := github.NewClient(&http.Client{
		Transport: roundTripperFunc(func(req *http.Request) *http.Response {
			code, header, body := handler(req)
			if header == nil {
				header = http.Header{}
			}
			header.Set("Content-Type", "application/json")
			return &http.Response{
				StatusCode: code,
				Header:     header,
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}
		}),
	})
	return client
}

func TestGitHub_GetWorkflowRun(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		respCode int
		respBody string
		want     *WorkflowRun
		wantErr  string
	}{
		{
			name:     "success",
			respCode: http.StatusOK,
			respBody: `{
				"id": 300,
				"workflow_id": 77,
				"run_number": 30,
				"run_attempt": 2,
				"status": "in_progress",
				"html_url": "https://github.com/abcxyz/guardian/actions/runs/300",
				"created_at": "2026-09-14T15:00:00Z",
				"run_started_at": "2026-09-14T16:00:00Z"
			}`,
			want: &WorkflowRun{
				ID:         300,
				WorkflowID: 77,
				RunNumber:  30,
				RunAttempt: 2,
				Status:     "in_progress",
				URL:        "https://github.com/abcxyz/guardian/actions/runs/300",
				StartedAt:  time.Date(2026, 9, 14, 16, 0, 0, 0, time.UTC),
			},
		},
		{
			name:     "falls_back_to_created_at",
			respCode: http.StatusOK,
			respBody: `{
				"id": 300,
				"workflow_id": 77,
				"run_number": 30,
				"status": "queued",
				"created_at": "2026-09-14T15:00:00Z"
			}`,
			want: &WorkflowRun{
				ID:         300,
				WorkflowID: 77,
				RunNumber:  30,
				Status:     "queued",
				StartedAt:  time.Date(2026, 9, 14, 15, 0, 0, 0, time.UTC),
			},
		},
		{
			name:     "not_retryable_error",
			respCode: http.StatusForbidden,
			respBody: `{"message": "Resource not accessible by integration"}`,
			wantErr:  "failed to get workflow run [300]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var gotPath string
			g := &GitHub{
				cfg: &gh.Config{
					GitHubOwner: "abcxyz",
					GitHubRepo:  "guardian",
					MaxRetries:  1,
					// go-retry requires a positive base delay.
					InitialRetryDelay: time.Millisecond,
					MaxRetryDelay:     time.Millisecond,
				},
				client: newTestGitHubRESTClient(t, func(req *http.Request) (int, http.Header, string) {
					gotPath = req.URL.Path
					return tc.respCode, nil, tc.respBody
				}),
			}

			got, err := g.GetWorkflowRun(t.Context(), 300)
			if err != nil {
				if tc.wantErr == "" || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("unexpected error: %v, want to contain: %q", err, tc.wantErr)
				}
				return
			} else if tc.wantErr != "" {
				t.Fatalf("expected error containing %q, got none", tc.wantErr)
			}

			if got, want := gotPath, "/repos/abcxyz/guardian/actions/runs/300"; got != want {
				t.Errorf("request path = %q, want %q", got, want)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("got mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGitHub_ListWorkflowRuns(t *testing.T) {
	t.Parallel()

	var gotQueries []string
	g := &GitHub{
		cfg: &gh.Config{
			GitHubOwner: "abcxyz",
			GitHubRepo:  "guardian",
			MaxRetries:  1,
			// go-retry requires a positive base delay.
			InitialRetryDelay: time.Millisecond,
			MaxRetryDelay:     time.Millisecond,
		},
		client: newTestGitHubRESTClient(t, func(req *http.Request) (int, http.Header, string) {
			if got, want := req.URL.Path, "/repos/abcxyz/guardian/actions/workflows/77/runs"; got != want {
				return http.StatusNotFound, nil, fmt.Sprintf(`{"message": "unexpected path %s"}`, got)
			}
			gotQueries = append(gotQueries, req.URL.Query().Encode())

			if req.URL.Query().Get("page") == "" {
				header := http.Header{}
				header.Set("Link", `<https://api.github.com/repos/abcxyz/guardian/actions/workflows/77/runs?page=2>; rel="next"`)
				return http.StatusOK, header, `{
					"total_count": 2,
					"workflow_runs": [
						{"id": 200, "workflow_id": 77, "run_number": 20, "status": "in_progress", "run_started_at": "2026-09-14T15:58:00Z"}
					]
				}`
			}
			return http.StatusOK, nil, `{
				"total_count": 2,
				"workflow_runs": [
					{"id": 300, "workflow_id": 77, "run_number": 30, "status": "in_progress", "run_started_at": "2026-09-14T16:00:00Z"}
				]
			}`
		}),
	}

	got, err := g.ListWorkflowRuns(t.Context(), 77, "in_progress")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []*WorkflowRun{
		{ID: 200, WorkflowID: 77, RunNumber: 20, Status: "in_progress", StartedAt: time.Date(2026, 9, 14, 15, 58, 0, 0, time.UTC)},
		{ID: 300, WorkflowID: 77, RunNumber: 30, Status: "in_progress", StartedAt: time.Date(2026, 9, 14, 16, 0, 0, 0, time.UTC)},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("runs mismatch (-want +got):\n%s", diff)
	}

	wantQueries := []string{
		"exclude_pull_requests=true&per_page=100&status=in_progress",
		"exclude_pull_requests=true&page=2&per_page=100&status=in_progress",
	}
	if diff := cmp.Diff(wantQueries, gotQueries); diff != "" {
		t.Errorf("queries mismatch (-want +got):\n%s", diff)
	}
}
