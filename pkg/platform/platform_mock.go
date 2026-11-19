// Copyright 2024 The Authors (see AUTHORS file)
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
	"context"
	"sync"
)

var _ Platform = (*MockPlatform)(nil)

type Request struct {
	Name   string
	Params []any
}

type MockPlatform struct {
	reqMu sync.Mutex
	Reqs  []*Request

	IsPullRequest bool
	IncludeTeams  bool

	AssignReviewersErr error
	ActorUsername      string
	GetPolicyDataErr   error
	DeleteReportErr    error
	ListReportsErr     error
	Reports            []*Report
	StoragePrefixResp  string
	StoragePrefixErr   error
	TeamApprovers      []string
	UserApprovers      []string
	UserAccessLevel    string
	UserTeams          []string

	ReportStatusErr             error
	ReportEntrypointsSummaryErr error
	ClearReportsErr             error

	ListChangeRequestsByCommitResp *ListChangeRequestsByCommitResponse
	ListChangeRequestsByCommitErr  error
	ListJobsResp                   []*Job
	ListJobsErr                    error
	CreateReportErr                error

	GetWorkflowRunResp *WorkflowRun
	GetWorkflowRunErr  error
	// ListWorkflowRunsFunc, if set, is called to produce the response for
	// ListWorkflowRuns. It allows tests to vary the response between calls.
	ListWorkflowRunsFunc func(call int, workflowID int64, status string) ([]*WorkflowRun, error)
	listWorkflowRunsCall int
}

func (m *MockPlatform) AssignReviewers(ctx context.Context, input *AssignReviewersInput) (*AssignReviewersResult, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name:   "AssignReviewers",
		Params: []any{input},
	})

	if m.AssignReviewersErr != nil {
		return nil, m.AssignReviewersErr
	}

	return &AssignReviewersResult{
		Teams: input.Teams,
		Users: input.Users,
	}, nil
}

type MockActorData struct {
	Username    string   `json:"username"`
	AccessLevel string   `json:"access_level"`
	Teams       []string `json:"teams,omitempty"`
}

type MockPolicyData struct {
	Approvers *GetLatestApproversResult `json:"approvers"`
	Actor     *MockActorData            `json:"actor"`
}

func (m *MockPlatform) GetUserRepoPermissions(ctx context.Context) (string, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name: "GetUserRepoPermissions",
	})

	return m.UserAccessLevel, nil
}

func (m *MockPlatform) GetLatestApprovers(ctx context.Context) (*GetLatestApproversResult, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name: "GetLatestApprovers",
	})

	var teams []string
	if m.IncludeTeams {
		teams = m.TeamApprovers
	}

	return &GetLatestApproversResult{
		Teams: teams,
		Users: m.UserApprovers,
	}, nil
}

func (m *MockPlatform) GetUserTeamMemberships(ctx context.Context, username string) ([]string, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name: "GetTeamMemberships",
	})

	return []string{}, nil
}

func (m *MockPlatform) GetPolicyData(ctx context.Context) (*GetPolicyDataResult, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs,
		&Request{Name: "GetTeamMemberships"},
		&Request{Name: "GetLatestApprovers"},
		&Request{Name: "GetUserRepoPermissions"},
	)

	if m.GetPolicyDataErr != nil {
		return nil, m.GetPolicyDataErr
	}

	var approverTeams, userTeams []string
	if m.IncludeTeams {
		userTeams = m.UserTeams
		approverTeams = m.TeamApprovers
	}

	var approvers *GetLatestApproversResult
	if m.IsPullRequest {
		approvers = &GetLatestApproversResult{
			Teams: approverTeams,
			Users: m.UserApprovers,
		}
	}

	return &GetPolicyDataResult{
		Mock: &MockPolicyData{
			Approvers: approvers,
			Actor: &MockActorData{
				Username:    m.ActorUsername,
				AccessLevel: m.UserAccessLevel,
				Teams:       userTeams,
			},
		},
	}, nil
}

func (m *MockPlatform) StoragePrefix(ctx context.Context) (string, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name: "StoragePrefix",
	})

	return m.StoragePrefixResp, m.StoragePrefixErr
}

// ReportStatus reports the status of a run.
func (m *MockPlatform) ReportStatus(ctx context.Context, s Status, p *StatusParams) error {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()

	// make a copy to prevent outside modification
	pCopy := new(StatusParams)
	*pCopy = *p

	m.Reqs = append(m.Reqs, &Request{
		Name:   "Status",
		Params: []any{s, pCopy},
	})

	return m.ReportStatusErr
}

// ListReports lists existing reports for an issue or change request.
func (m *MockPlatform) ListReports(ctx context.Context, changeRequestID int, opts *ListReportsOptions) (*ListReportsResult, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs,
		&Request{
			Name:   "ListReports",
			Params: []any{changeRequestID, opts},
		},
	)

	if m.ListReportsErr != nil {
		return nil, m.ListReportsErr
	}

	return &ListReportsResult{
		Reports: m.Reports,
	}, nil
}

// DeleteReport deletes an existing comment from an issue or change request.
func (m *MockPlatform) DeleteReport(ctx context.Context, id any) error {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs,
		&Request{
			Name:   "DeleteReport",
			Params: []any{id},
		},
	)

	if m.DeleteReportErr != nil {
		return m.DeleteReportErr
	}
	return nil
}

// ReportEntrypointsSummary reports the summary for the entrypoints command.
func (m *MockPlatform) ReportEntrypointsSummary(ctx context.Context, p *EntrypointsSummaryParams) error {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()

	// make a copy to prevent outside modification
	pCopy := new(EntrypointsSummaryParams)
	*pCopy = *p

	m.Reqs = append(m.Reqs, &Request{
		Name:   "EntrypointsSummary",
		Params: []any{pCopy},
	})

	return m.ReportEntrypointsSummaryErr
}

// ClearReports clears any existing reports that can be removed.
func (m *MockPlatform) ClearReports(ctx context.Context, changeRequestID int) error {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name:   "Clear",
		Params: []any{changeRequestID},
	})

	return m.ClearReportsErr
}

// ListChangeRequestsByCommit lists the change requests associated with a commit SHA.
func (m *MockPlatform) ListChangeRequestsByCommit(ctx context.Context, sha string, opts *ListChangeRequestsByCommitOptions) (*ListChangeRequestsByCommitResponse, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name:   "ListChangeRequestsByCommit",
		Params: []any{sha, opts},
	})

	if m.ListChangeRequestsByCommitErr != nil {
		return nil, m.ListChangeRequestsByCommitErr
	}
	return m.ListChangeRequestsByCommitResp, nil
}

// ListJobs lists the jobs from GHA workflows.
func (m *MockPlatform) ListJobs(ctx context.Context, runID int64) ([]*Job, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name:   "ListJobs",
		Params: []any{runID},
	})

	if m.ListJobsErr != nil {
		return nil, m.ListJobsErr
	}
	return m.ListJobsResp, nil
}

// GetWorkflowRun mock implementation.
func (m *MockPlatform) GetWorkflowRun(ctx context.Context, runID int64) (*WorkflowRun, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name:   "GetWorkflowRun",
		Params: []any{runID},
	})

	if m.GetWorkflowRunErr != nil {
		return nil, m.GetWorkflowRunErr
	}
	return m.GetWorkflowRunResp, nil
}

// ListWorkflowRuns mock implementation.
func (m *MockPlatform) ListWorkflowRuns(ctx context.Context, workflowID int64, status string) ([]*WorkflowRun, error) {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name:   "ListWorkflowRuns",
		Params: []any{workflowID, status},
	})

	call := m.listWorkflowRunsCall
	m.listWorkflowRunsCall++
	if m.ListWorkflowRunsFunc == nil {
		return nil, nil
	}
	return m.ListWorkflowRunsFunc(call, workflowID, status)
}

// CreateReport mock implementation.
func (m *MockPlatform) CreateReport(ctx context.Context, changeRequestID int, body string) error {
	m.reqMu.Lock()
	defer m.reqMu.Unlock()
	m.Reqs = append(m.Reqs, &Request{
		Name:   "CreateReport",
		Params: []any{changeRequestID, body},
	})

	return m.CreateReportErr
}
