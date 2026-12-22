// File handlers_test.go tests all six ConnectRPC bounded-context handlers
// end-to-end over HTTP using generated Connect clients and fake domain services.
package connectrpc_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	flowsk_audit_pb "github.com/mindmain/flowsk/gen/go/flowsk/audit/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/audit/v1/flowsk_audit_pbconnect"
	flowsk_language_pb "github.com/mindmain/flowsk/gen/go/flowsk/language/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/language/v1/flowsk_language_pbconnect"
	flowsk_objective_pb "github.com/mindmain/flowsk/gen/go/flowsk/objective/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/objective/v1/flowsk_objective_pbconnect"
	flowsk_project_pb "github.com/mindmain/flowsk/gen/go/flowsk/project/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/project/v1/flowsk_project_pbconnect"
	flowsk_question_pb "github.com/mindmain/flowsk/gen/go/flowsk/question/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/question/v1/flowsk_question_pbconnect"
	flowsk_task_pb "github.com/mindmain/flowsk/gen/go/flowsk/task/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/task/v1/flowsk_task_pbconnect"
	flowsk_workspace_pb "github.com/mindmain/flowsk/gen/go/flowsk/workspace/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/workspace/v1/flowsk_workspace_pbconnect"
	"github.com/mindmain/flowsk/internal/adapter/codemode"
	"github.com/mindmain/flowsk/internal/domain/audit"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/gitref"
	"github.com/mindmain/flowsk/internal/domain/objective"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
	"github.com/mindmain/flowsk/internal/language"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/audithandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/languagehandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/objectivehandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/projecthandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/questionhandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/taskhandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/workspacehandler"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeServiceContainer struct {
	wsSvc   workspace.Service
	projSvc project.Service
	objSvc  objective.Service
	taskSvc task.Service
	qSvc    question.Service
	exec    languagehandler.CodeExecutor
	guide   language.GuideProvider
	audSvc  audit.Service
}

func (f *fakeServiceContainer) WorkspaceService() workspace.Service        { return f.wsSvc }
func (f *fakeServiceContainer) ProjectService() project.Service            { return f.projSvc }
func (f *fakeServiceContainer) ObjectiveService() objective.Service        { return f.objSvc }
func (f *fakeServiceContainer) TaskService() task.Service                  { return f.taskSvc }
func (f *fakeServiceContainer) QuestionService() question.Service          { return f.qSvc }
func (f *fakeServiceContainer) CodeExecutor() languagehandler.CodeExecutor { return f.exec }
func (f *fakeServiceContainer) GuideProvider() language.GuideProvider      { return f.guide }
func (f *fakeServiceContainer) AuditService() audit.Service                { return f.audSvc }

// fakeWorkspaceService is a thread-safe in-memory double of workspace.Service.
type fakeWorkspaceService struct {
	mu         sync.RWMutex
	workspaces map[uuid.UUID]workspace.Workspace
	members    map[uuid.UUID][]workspace.WorkspaceMember
}

func newFakeWorkspaceService() *fakeWorkspaceService {
	return &fakeWorkspaceService{
		workspaces: make(map[uuid.UUID]workspace.Workspace),
		members:    make(map[uuid.UUID][]workspace.WorkspaceMember),
	}
}

func (s *fakeWorkspaceService) CreateWorkspace(ctx context.Context, in workspace.CreateWorkspaceInput) (workspace.Workspace, error) {
	id, err := authctx.FromContext(ctx)
	if err != nil {
		return workspace.Workspace{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	ws := workspace.Workspace{
		ID:          id.WorkspaceID,
		Slug:        in.Slug,
		Name:        in.Name,
		Description: in.Description,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	s.workspaces[ws.ID] = ws
	return ws, nil
}

func (s *fakeWorkspaceService) GetWorkspace(ctx context.Context, workspaceID uuid.UUID) (workspace.Workspace, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return workspace.Workspace{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ws, ok := s.workspaces[workspaceID]
	if !ok {
		return workspace.Workspace{}, errs.New(errs.ErrNotFound, "fakeWorkspaceService.GetWorkspace", "workspace not found")
	}
	return ws.Clone(), nil
}

func (s *fakeWorkspaceService) GetWorkspaceBySlug(ctx context.Context, slug string) (workspace.Workspace, error) {
	id, err := authctx.FromContext(ctx)
	if err != nil {
		return workspace.Workspace{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ws := range s.workspaces {
		if ws.Slug == slug && ws.ID == id.WorkspaceID {
			return ws.Clone(), nil
		}
	}
	return workspace.Workspace{}, errs.New(errs.ErrNotFound, "fakeWorkspaceService.GetWorkspaceBySlug", "workspace not found")
}

func (s *fakeWorkspaceService) ListWorkspaces(ctx context.Context) ([]workspace.Workspace, error) {
	id, err := authctx.FromContext(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []workspace.Workspace
	if ws, ok := s.workspaces[id.WorkspaceID]; ok {
		out = append(out, ws.Clone())
	}
	return out, nil
}

func (s *fakeWorkspaceService) UpdateWorkspace(ctx context.Context, in workspace.UpdateWorkspaceInput) (workspace.Workspace, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return workspace.Workspace{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, ok := s.workspaces[in.WorkspaceID]
	if !ok {
		return workspace.Workspace{}, errs.New(errs.ErrNotFound, "fakeWorkspaceService.UpdateWorkspace", "workspace not found")
	}
	if in.Name != nil {
		ws.Name = *in.Name
	}
	if in.Description != nil {
		ws.Description = *in.Description
	}
	ws.UpdatedAt = time.Now().UTC()
	s.workspaces[in.WorkspaceID] = ws
	return ws.Clone(), nil
}

func (s *fakeWorkspaceService) ArchiveWorkspace(ctx context.Context, workspaceID uuid.UUID) error {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.workspaces[workspaceID]; !ok {
		return errs.New(errs.ErrNotFound, "fakeWorkspaceService.ArchiveWorkspace", "workspace not found")
	}
	delete(s.workspaces, workspaceID)
	return nil
}

func (s *fakeWorkspaceService) UpsertMember(ctx context.Context, in workspace.UpsertMemberInput) (workspace.WorkspaceMember, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return workspace.WorkspaceMember{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	actorID := in.ActorID
	if actorID == uuid.Nil {
		actorID = uuid.New()
	}
	member := workspace.WorkspaceMember{
		WorkspaceID: in.WorkspaceID,
		ActorID:     actorID,
		Kind:        in.Kind,
		Handle:      in.Handle,
		DisplayName: in.DisplayName,
		Role:        in.Role,
		CreatedAt:   time.Now().UTC(),
	}
	s.members[in.WorkspaceID] = append(s.members[in.WorkspaceID], member)
	return member, nil
}

func (s *fakeWorkspaceService) ListMembers(ctx context.Context, workspaceID uuid.UUID) ([]workspace.WorkspaceMember, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	src := s.members[workspaceID]
	out := make([]workspace.WorkspaceMember, len(src))
	copy(out, src)
	return out, nil
}

// fakeProjectService is a thread-safe in-memory double of project.Service.
type fakeProjectService struct {
	mu       sync.RWMutex
	projects map[uuid.UUID]project.Project
	docs     map[uuid.UUID]string
}

func newFakeProjectService() *fakeProjectService {
	return &fakeProjectService{
		projects: make(map[uuid.UUID]project.Project),
		docs:     make(map[uuid.UUID]string),
	}
}

func (s *fakeProjectService) CreateProject(ctx context.Context, in project.CreateProjectInput) (project.Project, error) {
	id, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return project.Project{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	p := project.Project{
		ID:          uuid.New(),
		WorkspaceID: in.WorkspaceID,
		Slug:        in.Slug,
		KeyPrefix:   in.KeyPrefix,
		Name:        in.Name,
		Description: in.Description,
		Status:      project.StatusActive,
		TaskSeq:     0,
		CreatedBy:   id.ActorID,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	s.projects[p.ID] = p
	return p.Clone(), nil
}

func (s *fakeProjectService) GetProject(ctx context.Context, workspaceID, projectID uuid.UUID) (project.Project, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return project.Project{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.projects[projectID]
	if !ok || p.WorkspaceID != workspaceID {
		return project.Project{}, errs.New(errs.ErrNotFound, "fakeProjectService.GetProject", "project not found")
	}
	return p.Clone(), nil
}

func (s *fakeProjectService) GetProjectBySlug(ctx context.Context, workspaceID uuid.UUID, slug string) (project.Project, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return project.Project{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, p := range s.projects {
		if p.WorkspaceID == workspaceID && p.Slug == slug {
			return p.Clone(), nil
		}
	}
	return project.Project{}, errs.New(errs.ErrNotFound, "fakeProjectService.GetProjectBySlug", "project not found")
}

func (s *fakeProjectService) ListProjects(ctx context.Context, filter project.ListProjectsFilter) ([]project.Project, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, filter.WorkspaceID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []project.Project
	for _, p := range s.projects {
		if p.WorkspaceID != filter.WorkspaceID {
			continue
		}
		if filter.Status != nil && p.Status != *filter.Status {
			continue
		}
		out = append(out, p.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	if int(filter.Offset) >= len(out) {
		return nil, nil
	}
	out = out[filter.Offset:]
	if filter.Limit > 0 && len(out) > int(filter.Limit) {
		out = out[:filter.Limit]
	}
	return out, nil
}

func (s *fakeProjectService) UpdateProject(ctx context.Context, in project.UpdateProjectInput) (project.Project, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return project.Project{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[in.ProjectID]
	if !ok || p.WorkspaceID != in.WorkspaceID {
		return project.Project{}, errs.New(errs.ErrNotFound, "fakeProjectService.UpdateProject", "project not found")
	}
	if in.Name != nil {
		p.Name = *in.Name
	}
	if in.Description != nil {
		p.Description = *in.Description
	}
	if in.Status != nil {
		p.Status = *in.Status
	}
	p.UpdatedAt = time.Now().UTC()
	s.projects[p.ID] = p
	return p.Clone(), nil
}

func (s *fakeProjectService) DeleteProject(ctx context.Context, workspaceID, projectID uuid.UUID) error {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[projectID]
	if !ok || p.WorkspaceID != workspaceID {
		return errs.New(errs.ErrNotFound, "fakeProjectService.DeleteProject", "project not found")
	}
	delete(s.projects, projectID)
	return nil
}

func (s *fakeProjectService) BindSubproject(ctx context.Context, in project.BindSubprojectInput) (project.ProjectBinding, error) {
	id, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return project.ProjectBinding{}, err
	}
	now := time.Now().UTC()
	return project.ProjectBinding{
		ID:              uuid.New(),
		WorkspaceID:     in.WorkspaceID,
		ParentProjectID: in.ParentProjectID,
		ChildProjectID:  in.ChildProjectID,
		ScopeSubpath:    in.ScopeSubpath,
		CreatedBy:       id.ActorID,
		CreatedAt:       now,
		UpdatedAt:       now,
	}, nil
}

func (s *fakeProjectService) UnbindSubproject(ctx context.Context, in project.UnbindSubprojectInput) (bool, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return false, err
	}
	return true, nil
}

func (s *fakeProjectService) ListBindings(ctx context.Context, filter project.ListBindingsFilter) ([]project.ProjectBinding, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, filter.WorkspaceID); err != nil {
		return nil, err
	}
	return nil, nil
}

func (s *fakeProjectService) GetProjectMarkdown(ctx context.Context, workspaceID, projectID uuid.UUID) (string, bool, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return "", false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.projects[projectID]
	if !ok || p.WorkspaceID != workspaceID {
		return "", false, errs.New(errs.ErrNotFound, "fakeProjectService.GetProjectMarkdown", "project not found")
	}
	md, exists := s.docs[projectID]
	return md, exists, nil
}

func (s *fakeProjectService) PutProjectMarkdown(ctx context.Context, workspaceID, projectID uuid.UUID, markdown string) (project.Project, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return project.Project{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[projectID]
	if !ok || p.WorkspaceID != workspaceID {
		return project.Project{}, errs.New(errs.ErrNotFound, "fakeProjectService.PutProjectMarkdown", "project not found")
	}
	s.docs[projectID] = markdown
	p.HasMarkdownDoc = strings.TrimSpace(markdown) != ""
	p.UpdatedAt = time.Now().UTC()
	s.projects[projectID] = p
	return p.Clone(), nil
}

func (s *fakeProjectService) DeleteProjectMarkdown(ctx context.Context, workspaceID, projectID uuid.UUID) (project.Project, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return project.Project{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[projectID]
	if !ok || p.WorkspaceID != workspaceID {
		return project.Project{}, errs.New(errs.ErrNotFound, "fakeProjectService.DeleteProjectMarkdown", "project not found")
	}
	delete(s.docs, projectID)
	p.HasMarkdownDoc = false
	p.UpdatedAt = time.Now().UTC()
	s.projects[projectID] = p
	return p.Clone(), nil
}

// fakeObjectiveService is a thread-safe in-memory double of objective.Service.
type fakeObjectiveService struct {
	mu         sync.RWMutex
	objectives map[uuid.UUID]objective.Objective
}

func newFakeObjectiveService() *fakeObjectiveService {
	return &fakeObjectiveService{objectives: make(map[uuid.UUID]objective.Objective)}
}

func (s *fakeObjectiveService) CreateObjective(ctx context.Context, in objective.CreateObjectiveInput) (objective.Objective, error) {
	id, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return objective.Objective{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	st := in.Status
	if st == "" {
		st = objective.StatusDraft
	}
	o := objective.Objective{
		ID:              uuid.New(),
		WorkspaceID:     in.WorkspaceID,
		ProjectID:       in.ProjectID,
		Slug:            in.Slug,
		Title:           in.Title,
		Summary:         in.Summary,
		SuccessCriteria: append([]string(nil), in.SuccessCriteria...),
		Status:          st,
		PriorityRank:    in.PriorityRank,
		TargetDate:      in.TargetDate,
		GitBranch:       strings.TrimSpace(in.GitBranch),
		CreatedBy:       id.ActorID,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	s.objectives[o.ID] = o
	return o.Clone(), nil
}

func (s *fakeObjectiveService) GetObjective(ctx context.Context, workspaceID, objectiveID uuid.UUID) (objective.Objective, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return objective.Objective{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	o, ok := s.objectives[objectiveID]
	if !ok || o.WorkspaceID != workspaceID {
		return objective.Objective{}, errs.New(errs.ErrNotFound, "fakeObjectiveService.GetObjective", "objective not found")
	}
	return o.Clone(), nil
}

func (s *fakeObjectiveService) GetObjectiveBySlug(ctx context.Context, workspaceID, projectID uuid.UUID, slug string) (objective.Objective, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return objective.Objective{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, o := range s.objectives {
		if o.WorkspaceID == workspaceID && o.ProjectID == projectID && o.Slug == slug {
			return o.Clone(), nil
		}
	}
	return objective.Objective{}, errs.New(errs.ErrNotFound, "fakeObjectiveService.GetObjectiveBySlug", "objective not found")
}

func (s *fakeObjectiveService) ListObjectives(ctx context.Context, filter objective.ListObjectivesFilter) ([]objective.Objective, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, filter.WorkspaceID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []objective.Objective
	for _, o := range s.objectives {
		if o.WorkspaceID != filter.WorkspaceID {
			continue
		}
		if filter.ProjectID != uuid.Nil && o.ProjectID != filter.ProjectID {
			continue
		}
		if filter.Status != nil && o.Status != *filter.Status {
			continue
		}
		if filter.UnbranchedOnly && o.GitBranch != "" {
			continue
		}
		if eff := gitref.EffectiveFilter(filter.GitBranch); !filter.UnbranchedOnly && eff != "" && o.GitBranch != eff {
			continue
		}
		out = append(out, o.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	if int(filter.Offset) >= len(out) {
		return nil, nil
	}
	out = out[filter.Offset:]
	if filter.Limit > 0 && len(out) > int(filter.Limit) {
		out = out[:filter.Limit]
	}
	return out, nil
}

func (s *fakeObjectiveService) UpdateObjective(ctx context.Context, in objective.UpdateObjectiveInput) (objective.Objective, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return objective.Objective{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objectives[in.ObjectiveID]
	if !ok || o.WorkspaceID != in.WorkspaceID {
		return objective.Objective{}, errs.New(errs.ErrNotFound, "fakeObjectiveService.UpdateObjective", "objective not found")
	}
	if in.Title != nil {
		o.Title = *in.Title
	}
	if in.Summary != nil {
		o.Summary = *in.Summary
	}
	if in.SuccessCriteria != nil {
		o.SuccessCriteria = append([]string(nil), in.SuccessCriteria...)
	}
	if in.Status != nil {
		o.Status = *in.Status
	}
	if in.TargetDate != nil {
		if in.TargetDate.IsZero() {
			o.TargetDate = nil
		} else {
			cp := *in.TargetDate
			o.TargetDate = &cp
		}
	}
	if in.GitBranch != nil {
		o.GitBranch = strings.TrimSpace(*in.GitBranch)
	}
	o.UpdatedAt = time.Now().UTC()
	s.objectives[o.ID] = o
	return o.Clone(), nil
}

func (s *fakeObjectiveService) DeleteObjective(ctx context.Context, workspaceID, objectiveID uuid.UUID) error {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objectives[objectiveID]
	if !ok || o.WorkspaceID != workspaceID {
		return errs.New(errs.ErrNotFound, "fakeObjectiveService.DeleteObjective", "objective not found")
	}
	delete(s.objectives, objectiveID)
	return nil
}

func (s *fakeObjectiveService) CompletePlan(ctx context.Context, in objective.CompletePlanInput) (objective.Objective, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return objective.Objective{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objectives[in.ObjectiveID]
	if !ok || o.WorkspaceID != in.WorkspaceID {
		return objective.Objective{}, errs.New(errs.ErrNotFound, "fakeObjectiveService.CompletePlan", "objective not found")
	}
	if o.Status == objective.StatusAchieved || o.Status == objective.StatusDropped {
		return objective.Objective{}, errs.New(errs.ErrPreconditionFailed, "fakeObjectiveService.CompletePlan", "cannot mark plan completed for a closed objective")
	}
	if o.Status == objective.StatusDraft {
		o.Status = objective.StatusActive
	}
	o.UpdatedAt = time.Now().UTC()
	s.objectives[o.ID] = o
	return o.Clone(), nil
}

// fakeTaskService is a thread-safe in-memory double of task.Service.
type fakeTaskService struct {
	mu              sync.RWMutex
	seq             int64
	tasks           map[uuid.UUID]task.Task
	relations       map[uuid.UUID]task.TaskRelation
	comments        map[uuid.UUID][]task.TaskComment
	docs            map[uuid.UUID]string
	objSvc          *fakeObjectiveService
	lastReleaseTask task.ReleaseTaskInput
}

func newFakeTaskService() *fakeTaskService {
	return &fakeTaskService{
		tasks:     make(map[uuid.UUID]task.Task),
		relations: make(map[uuid.UUID]task.TaskRelation),
		comments:  make(map[uuid.UUID][]task.TaskComment),
		docs:      make(map[uuid.UUID]string),
	}
}

func (s *fakeTaskService) CreateTask(ctx context.Context, in task.CreateTaskInput) (task.Task, error) {
	id, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return task.Task{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.ExternalID != "" {
		for _, ex := range s.tasks {
			if ex.WorkspaceID == in.WorkspaceID && ex.ProjectID == in.ProjectID && ex.ExternalID == in.ExternalID {
				return task.Task{}, errs.New(errs.ErrConflict, "fakeTaskService.CreateTask", "external_id already exists in project")
			}
		}
	}
	s.seq++
	now := time.Now().UTC()
	st := in.Status
	if st == "" {
		st = task.StatusReady
	}
	t := task.Task{
		ID:                 uuid.New(),
		WorkspaceID:        in.WorkspaceID,
		ProjectID:          in.ProjectID,
		ObjectiveID:        in.ObjectiveID,
		ParentTaskID:       in.ParentTaskID,
		Key:                fmt.Sprintf("FLW-%d", s.seq),
		ExternalID:         in.ExternalID,
		Kind:               in.Kind,
		Title:              in.Title,
		Description:        in.Description,
		AcceptanceCriteria: append([]string(nil), in.AcceptanceCriteria...),
		Status:             st,
		Priority:           in.Priority,
		AssigneeActorID:    in.AssigneeActorID,
		Tags:               append([]string(nil), in.Tags...),
		GitBranch:          strings.TrimSpace(in.GitBranch),
		Version:            1,
		CreatedBy:          id.ActorID,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	s.tasks[t.ID] = t
	return t.Clone(), nil
}

func (s *fakeTaskService) GetTask(ctx context.Context, workspaceID, taskID uuid.UUID) (task.Task, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return task.Task{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tasks[taskID]
	if !ok || t.WorkspaceID != workspaceID {
		return task.Task{}, errs.New(errs.ErrNotFound, "fakeTaskService.GetTask", "task not found")
	}
	return t.Clone(), nil
}

func (s *fakeTaskService) GetTaskByKey(ctx context.Context, workspaceID uuid.UUID, key string) (task.Task, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return task.Task{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, t := range s.tasks {
		if t.WorkspaceID == workspaceID && t.Key == key {
			return t.Clone(), nil
		}
	}
	return task.Task{}, errs.New(errs.ErrNotFound, "fakeTaskService.GetTaskByKey", "task not found")
}

func (s *fakeTaskService) GetTaskByExternalID(ctx context.Context, workspaceID, projectID uuid.UUID, externalID string) (task.Task, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return task.Task{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, t := range s.tasks {
		if t.WorkspaceID == workspaceID && t.ProjectID == projectID && t.ExternalID != "" && t.ExternalID == externalID {
			return t.Clone(), nil
		}
	}
	return task.Task{}, errs.New(errs.ErrNotFound, "fakeTaskService.GetTaskByExternalID", "task not found")
}

func (s *fakeTaskService) ListTasksByExternalProvider(ctx context.Context, workspaceID, projectID uuid.UUID, provider string) ([]task.Task, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []task.Task
	for _, t := range s.tasks {
		if t.WorkspaceID == workspaceID && t.ProjectID == projectID && t.ExternalProvider == provider {
			out = append(out, t.Clone())
		}
	}
	return out, nil
}

func (s *fakeTaskService) UpdateTask(ctx context.Context, in task.UpdateTaskInput) (task.Task, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return task.Task{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[in.TaskID]
	if !ok || t.WorkspaceID != in.WorkspaceID {
		return task.Task{}, errs.New(errs.ErrNotFound, "fakeTaskService.UpdateTask", "task not found")
	}
	if in.ExternalID != nil {
		if *in.ExternalID != "" && *in.ExternalID != t.ExternalID {
			for _, ex := range s.tasks {
				if ex.ID != t.ID && ex.WorkspaceID == t.WorkspaceID && ex.ProjectID == t.ProjectID && ex.ExternalID == *in.ExternalID {
					return task.Task{}, errs.New(errs.ErrConflict, "fakeTaskService.UpdateTask", "external_id already exists in project")
				}
			}
		}
		t.ExternalID = *in.ExternalID
	}
	if in.Title != nil {
		t.Title = *in.Title
	}
	if in.Description != nil {
		t.Description = *in.Description
	}
	if in.Priority != nil {
		t.Priority = *in.Priority
	}
	if in.Kind != nil {
		t.Kind = *in.Kind
	}
	if in.Tags != nil {
		t.Tags = append([]string(nil), in.Tags...)
	}
	if in.ExternalProvider != nil {
		t.ExternalProvider = *in.ExternalProvider
	}
	if in.ExternalURL != nil {
		t.ExternalURL = *in.ExternalURL
	}
	if in.ExternalStatus != nil {
		t.ExternalStatus = *in.ExternalStatus
	}
	if in.ExternalUpdatedAt != nil {
		t.ExternalUpdatedAt = in.ExternalUpdatedAt
	}
	if in.LastSyncedAt != nil && !in.LastSyncedAt.IsZero() {
		ts := in.LastSyncedAt.UTC()
		t.LastSyncedAt = &ts
	}
	if in.ExternalContentHash != nil {
		t.ExternalContentHash = *in.ExternalContentHash
	}
	if in.ExternalUpstreamDrifted != nil {
		t.ExternalUpstreamDrifted = *in.ExternalUpstreamDrifted
	}
	if in.AcknowledgeExternalDrift {
		t.ExternalUpstreamDrifted = false
	}
	if in.GitBranch != nil {
		t.GitBranch = strings.TrimSpace(*in.GitBranch)
	}
	t.UpdatedAt = time.Now().UTC()
	s.tasks[t.ID] = t
	return t.Clone(), nil
}

func (s *fakeTaskService) SyncTaskExternalMetadata(ctx context.Context, in task.SyncTaskExternalMetadataInput) (task.Task, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return task.Task{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[in.TaskID]
	if !ok || t.WorkspaceID != in.WorkspaceID {
		return task.Task{}, errs.New(errs.ErrNotFound, "fakeTaskService.SyncTaskExternalMetadata", "task not found")
	}
	if in.ExternalProvider != nil {
		t.ExternalProvider = *in.ExternalProvider
	}
	if in.ExternalURL != nil {
		t.ExternalURL = *in.ExternalURL
	}
	if in.ExternalStatus != nil {
		t.ExternalStatus = *in.ExternalStatus
	}
	if in.ExternalUpdatedAt != nil {
		t.ExternalUpdatedAt = in.ExternalUpdatedAt
	}
	if in.LastSyncedAt != nil && !in.LastSyncedAt.IsZero() {
		ts := in.LastSyncedAt.UTC()
		t.LastSyncedAt = &ts
	} else {
		now := time.Now().UTC()
		t.LastSyncedAt = &now
	}
	if in.ExternalContentHash != nil {
		t.ExternalContentHash = *in.ExternalContentHash
	}
	if in.ExternalUpstreamDrifted != nil {
		t.ExternalUpstreamDrifted = *in.ExternalUpstreamDrifted
	}
	if in.AcknowledgeExternalDrift {
		t.ExternalUpstreamDrifted = false
	}
	s.tasks[t.ID] = t
	return t.Clone(), nil
}

func (s *fakeTaskService) TransitionTask(ctx context.Context, in task.TransitionTaskInput) (task.Task, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return task.Task{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[in.TaskID]
	if !ok || t.WorkspaceID != in.WorkspaceID {
		return task.Task{}, errs.New(errs.ErrNotFound, "fakeTaskService.TransitionTask", "task not found")
	}
	t.Status = in.TargetStatus
	if in.ReleaseActiveLease {
		t.ActiveLease = nil
	}
	now := time.Now().UTC()
	if t.Status.IsTerminal() {
		t.CompletedAt = &now
	}
	t.UpdatedAt = now
	s.tasks[t.ID] = t
	return t.Clone(), nil
}

func (s *fakeTaskService) DeleteTask(ctx context.Context, workspaceID, taskID uuid.UUID) error {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, taskID)
	return nil
}

func (s *fakeTaskService) ClaimTask(ctx context.Context, in task.ClaimTaskInput) (task.ClaimLease, error) {
	id, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return task.ClaimLease{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[in.TaskID]
	if !ok || t.WorkspaceID != in.WorkspaceID {
		return task.ClaimLease{}, errs.New(errs.ErrNotFound, "fakeTaskService.ClaimTask", "task not found")
	}
	now := time.Now().UTC()
	if t.ActiveLease != nil && !t.ActiveLease.IsExpiredAt(now) && t.ActiveLease.HolderActorID != id.ActorID {
		return task.ClaimLease{}, errs.New(errs.ErrLeaseHeld, "fakeTaskService.ClaimTask", "task lease is already held by another actor")
	}
	ttl := in.TTLSeconds
	if ttl <= 0 {
		ttl = 1800
	}
	lease := task.ClaimLease{
		TaskID:        t.ID,
		WorkspaceID:   t.WorkspaceID,
		LeaseToken:    "tok-" + uuid.NewString(),
		HolderActorID: id.ActorID,
		HolderKind:    id.Kind,
		HolderHandle:  id.Handle,
		AcquiredAt:    now,
		HeartbeatAt:   now,
		ExpiresAt:     now.Add(time.Duration(ttl) * time.Second),
	}
	t.ActiveLease = &lease
	if in.AutoTransitionInProgress && t.Status == task.StatusReady {
		t.Status = task.StatusInProgress
	}
	s.tasks[t.ID] = t
	return lease, nil
}

func (s *fakeTaskService) ReleaseTask(ctx context.Context, in task.ReleaseTaskInput) error {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastReleaseTask = in
	t, ok := s.tasks[in.TaskID]
	if !ok || t.WorkspaceID != in.WorkspaceID {
		return errs.New(errs.ErrNotFound, "fakeTaskService.ReleaseTask", "task not found")
	}
	t.ActiveLease = nil
	s.tasks[t.ID] = t
	return nil
}

func (s *fakeTaskService) effectiveBranchLocked(t task.Task) string {
	objBranch := ""
	if s.objSvc != nil && t.ObjectiveID != nil && *t.ObjectiveID != uuid.Nil {
		s.objSvc.mu.RLock()
		if obj, ok := s.objSvc.objectives[*t.ObjectiveID]; ok {
			objBranch = obj.GitBranch
		}
		s.objSvc.mu.RUnlock()
	}
	return gitref.EffectiveTaskBranch(t.GitBranch, objBranch)
}

func (s *fakeTaskService) PollWorkQueue(ctx context.Context, filter task.AgentWorkQueueFilter) ([]task.CompactTaskSummary, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, filter.WorkspaceID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	effFilter := gitref.EffectiveFilter(filter.GitBranch)
	var out []task.CompactTaskSummary
	for _, t := range s.tasks {
		if t.WorkspaceID != filter.WorkspaceID {
			continue
		}
		if filter.ProjectID != uuid.Nil && t.ProjectID != filter.ProjectID {
			continue
		}
		if filter.ExternalID != "" && t.ExternalID != filter.ExternalID {
			continue
		}
		effTaskBranch := s.effectiveBranchLocked(t)
		if filter.UnbranchedOnly && effTaskBranch != "" {
			continue
		}
		if !filter.UnbranchedOnly && effFilter != "" && effTaskBranch != effFilter {
			continue
		}
		if filter.OnlyUnclaimed && t.ActiveLease != nil {
			continue
		}
		if len(filter.Statuses) > 0 {
			okStatus := false
			for _, st := range filter.Statuses {
				if t.Status == st {
					okStatus = true
					break
				}
			}
			if !okStatus {
				continue
			}
		}
		var holder string
		var expires *time.Time
		if t.ActiveLease != nil {
			holder = t.ActiveLease.HolderHandle
			exp := t.ActiveLease.ExpiresAt
			expires = &exp
		}
		out = append(out, task.CompactTaskSummary{
			ID:             t.ID,
			Key:            t.Key,
			ExternalID:     t.ExternalID,
			Kind:           t.Kind,
			Title:          t.Title,
			Status:         t.Status,
			Priority:       t.Priority,
			HolderHandle:   holder,
			LeaseExpiresAt: expires,
			HasMarkdownDoc: t.HasMarkdownDoc,
			GitBranch:      effTaskBranch,
			UpdatedAt:      t.UpdatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	if filter.Limit > 0 && len(out) > int(filter.Limit) {
		out = out[:filter.Limit]
	}
	return out, nil
}

func (s *fakeTaskService) GetProjectDigest(ctx context.Context, workspaceID, projectID uuid.UUID, opts task.DigestOptions) (task.ProjectDigest, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return task.ProjectDigest{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	effBranch := gitref.EffectiveFilter(opts.GitBranch)
	counts := make(map[task.Status]int32)
	var ready []task.CompactTaskSummary
	for _, t := range s.tasks {
		if t.WorkspaceID == workspaceID && t.ProjectID == projectID {
			effTaskBranch := s.effectiveBranchLocked(t)
			if effBranch != "" && effTaskBranch != effBranch {
				continue
			}
			counts[t.Status]++
			if t.Status == task.StatusReady && t.ActiveLease == nil {
				ready = append(ready, task.CompactTaskSummary{
					ID:        t.ID,
					Key:       t.Key,
					Kind:      t.Kind,
					Title:     t.Title,
					Status:    t.Status,
					Priority:  t.Priority,
					GitBranch: effTaskBranch,
				})
			}
		}
	}
	return task.ProjectDigest{
		WorkspaceID:      workspaceID,
		ProjectID:        projectID,
		ProjectSlug:      "core",
		ProjectKeyPrefix: "FLW",
		GitBranch:        effBranch,
		GeneratedAt:      time.Now().UTC(),
		CountsByStatus:   counts,
		ReadyQueue:       ready,
	}, nil
}

func (s *fakeTaskService) AddRelation(ctx context.Context, in task.AddRelationInput) (task.TaskRelation, error) {
	id, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return task.TaskRelation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rel := task.TaskRelation{
		ID:           uuid.New(),
		WorkspaceID:  in.WorkspaceID,
		SourceTaskID: in.SourceTaskID,
		TargetTaskID: in.TargetTaskID,
		Type:         in.Type,
		Note:         in.Note,
		CreatedBy:    id.ActorID,
		CreatedAt:    time.Now().UTC(),
	}
	s.relations[rel.ID] = rel
	return rel, nil
}

func (s *fakeTaskService) RemoveRelation(ctx context.Context, workspaceID, relationID uuid.UUID) error {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.relations, relationID)
	return nil
}

func (s *fakeTaskService) ListRelations(ctx context.Context, workspaceID, taskID uuid.UUID) ([]task.TaskRelation, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []task.TaskRelation
	for _, r := range s.relations {
		if r.WorkspaceID == workspaceID && (r.SourceTaskID == taskID || r.TargetTaskID == taskID) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *fakeTaskService) ListWorkspaceRelations(ctx context.Context, workspaceID uuid.UUID) ([]task.TaskRelation, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []task.TaskRelation
	for _, r := range s.relations {
		if r.WorkspaceID == workspaceID {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *fakeTaskService) AddComment(ctx context.Context, in task.AddCommentInput) (task.TaskComment, error) {
	id, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return task.TaskComment{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := task.TaskComment{
		ID:            uuid.New(),
		WorkspaceID:   in.WorkspaceID,
		TaskID:        in.TaskID,
		AuthorActorID: id.ActorID,
		AuthorKind:    id.Kind,
		AuthorHandle:  id.Handle,
		Kind:          in.Kind,
		Body:          in.Body,
		CreatedAt:     time.Now().UTC(),
	}
	s.comments[in.TaskID] = append(s.comments[in.TaskID], c)
	return c, nil
}

func (s *fakeTaskService) ListComments(ctx context.Context, workspaceID, taskID uuid.UUID, _ int32) ([]task.TaskComment, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	src := s.comments[taskID]
	out := make([]task.TaskComment, len(src))
	copy(out, src)
	return out, nil
}

func (s *fakeTaskService) GetTaskMarkdown(ctx context.Context, workspaceID, taskID uuid.UUID) (string, bool, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return "", false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tasks[taskID]
	if !ok || t.WorkspaceID != workspaceID {
		return "", false, errs.New(errs.ErrNotFound, "fakeTaskService.GetTaskMarkdown", "task not found")
	}
	md, exists := s.docs[taskID]
	return md, exists, nil
}

func (s *fakeTaskService) PutTaskMarkdown(ctx context.Context, workspaceID, taskID uuid.UUID, markdown string) (task.Task, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return task.Task{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok || t.WorkspaceID != workspaceID {
		return task.Task{}, errs.New(errs.ErrNotFound, "fakeTaskService.PutTaskMarkdown", "task not found")
	}
	s.docs[taskID] = markdown
	t.HasMarkdownDoc = strings.TrimSpace(markdown) != ""
	t.UpdatedAt = time.Now().UTC()
	s.tasks[taskID] = t
	return t.Clone(), nil
}

func (s *fakeTaskService) DeleteTaskMarkdown(ctx context.Context, workspaceID, taskID uuid.UUID) (task.Task, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return task.Task{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok || t.WorkspaceID != workspaceID {
		return task.Task{}, errs.New(errs.ErrNotFound, "fakeTaskService.DeleteTaskMarkdown", "task not found")
	}
	delete(s.docs, taskID)
	t.HasMarkdownDoc = false
	t.UpdatedAt = time.Now().UTC()
	s.tasks[taskID] = t
	return t.Clone(), nil
}

func (s *fakeTaskService) PurgeArchivedTasks(ctx context.Context, workspaceID uuid.UUID) (task.PurgeArchivedResult, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return task.PurgeArchivedResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var res task.PurgeArchivedResult
	for id, t := range s.tasks {
		if t.WorkspaceID == workspaceID && t.Status == task.StatusArchived {
			res.DeletedTaskCount++
			res.DeletedTaskKeys = append(res.DeletedTaskKeys, t.Key)
			if _, ok := s.docs[id]; ok {
				delete(s.docs, id)
				res.DeletedMarkdownCount++
			}
			delete(s.tasks, id)
		}
	}
	return res, nil
}

func (s *fakeTaskService) InspectOrphans(ctx context.Context, workspaceID uuid.UUID) (task.OrphanResourcesReport, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return task.OrphanResourcesReport{}, err
	}
	return task.OrphanResourcesReport{}, nil
}

func (s *fakeTaskService) PruneOrphans(ctx context.Context, workspaceID uuid.UUID, dryRun bool) (task.PruneResourcesResult, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return task.PruneResourcesResult{}, err
	}
	return task.PruneResourcesResult{DryRun: dryRun}, nil
}

// fakeCodeExecutor is a deterministic double of languagehandler.CodeExecutor.
type fakeCodeExecutor struct {
	mu        sync.Mutex
	lastInput codemode.ExecuteInput
}

func (e *fakeCodeExecutor) Execute(ctx context.Context, in codemode.ExecuteInput) (codemode.ExecuteOutput, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return codemode.ExecuteOutput{}, err
	}
	e.mu.Lock()
	e.lastInput = in
	e.mu.Unlock()
	if strings.Contains(in.Script, "flowsk.board()") {
		return codemode.ExecuteOutput{
			Committed: false,
			DryRun:    in.DryRun,
			Mutations: 0,
			Summary:   `{"ready":0}`,
		}, nil
	}
	return codemode.ExecuteOutput{
		Committed: !in.DryRun,
		DryRun:    in.DryRun,
		Mutations: 1,
		Summary:   `{"key":"FLW-99"}`,
	}, nil
}

// fakeAuditService is a deterministic double of audit.Service.
type fakeAuditService struct {
	record  audit.Record
	records []audit.Record
}

func (s *fakeAuditService) allRecords() []audit.Record {
	if len(s.records) > 0 {
		return s.records
	}
	if s.record.ID != uuid.Nil {
		return []audit.Record{s.record}
	}
	return nil
}

func (s *fakeAuditService) GetRecord(ctx context.Context, workspaceID, auditID uuid.UUID) (audit.Record, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return audit.Record{}, err
	}
	for _, rec := range s.allRecords() {
		if rec.ID == auditID && rec.WorkspaceID == workspaceID {
			return rec.Clone(), nil
		}
	}
	return audit.Record{}, errs.New(errs.ErrNotFound, "fakeAuditService.GetRecord", "audit record not found")
}

func (s *fakeAuditService) QueryRecords(ctx context.Context, filter audit.QueryFilter) ([]audit.Record, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, filter.WorkspaceID); err != nil {
		return nil, err
	}
	var matched []audit.Record
	for _, rec := range s.allRecords() {
		if rec.WorkspaceID != filter.WorkspaceID {
			continue
		}
		matched = append(matched, rec.Clone())
	}
	if int(filter.Offset) >= len(matched) {
		return nil, nil
	}
	matched = matched[filter.Offset:]
	if filter.Limit > 0 && len(matched) > int(filter.Limit) {
		matched = matched[:filter.Limit]
	}
	return matched, nil
}

// fakeQuestionService is a thread-safe in-memory double of question.Service.
type fakeQuestionService struct {
	mu        sync.RWMutex
	seq       int64
	questions map[uuid.UUID]question.Question
}

func newFakeQuestionService() *fakeQuestionService {
	return &fakeQuestionService{
		questions: make(map[uuid.UUID]question.Question),
	}
}

func (s *fakeQuestionService) CreateQuestion(ctx context.Context, in question.CreateQuestionInput) (question.Question, error) {
	id, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return question.Question{}, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return question.Question{}, errs.Validation("fakeQuestionService.CreateQuestion", "title is required", errs.FieldViolation{
			Field:       "title",
			Description: "title must not be empty",
		})
	}
	priority := int32(2)
	if in.PriorityRank != nil {
		priority = *in.PriorityRank
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	now := time.Now().UTC()
	var objCopy, taskCopy *uuid.UUID
	if in.ObjectiveID != nil {
		v := *in.ObjectiveID
		objCopy = &v
	}
	if in.TaskID != nil {
		v := *in.TaskID
		taskCopy = &v
	}
	taskIDs := append([]uuid.UUID(nil), in.TaskIDs...)
	if taskCopy != nil && len(taskIDs) == 0 {
		taskIDs = []uuid.UUID{*taskCopy}
	} else if taskCopy == nil && len(taskIDs) > 0 {
		first := taskIDs[0]
		taskCopy = &first
	}
	if !in.Force {
		for _, existing := range s.questions {
			if existing.WorkspaceID == in.WorkspaceID && existing.ProjectID == in.ProjectID &&
				existing.DeletedAt == nil && existing.Status != question.StatusDismissed &&
				strings.EqualFold(existing.Title, title) {
				return question.Question{}, errs.New(errs.ErrConflict, "fakeQuestionService.CreateQuestion",
					fmt.Sprintf("similar question(s) already exist: %s [%s] %q", existing.Identifier, existing.Status, existing.Title))
			}
		}
	}
	mode := in.AnswerMode
	if mode == "" {
		if len(in.Options) > 0 {
			mode = question.AnswerModeSingleSelect
		} else {
			mode = question.AnswerModeText
		}
	}
	allowCustom := true
	if in.AllowCustomAnswer != nil {
		allowCustom = *in.AllowCustomAnswer
	}
	q := question.Question{
		ID:                uuid.New(),
		WorkspaceID:       in.WorkspaceID,
		ProjectID:         in.ProjectID,
		ObjectiveID:       objCopy,
		TaskID:            taskCopy,
		TaskIDs:           taskIDs,
		SequenceNumber:    s.seq,
		Identifier:        fmt.Sprintf("FLW-Q%d", s.seq),
		Title:             title,
		Context:           strings.TrimSpace(in.Context),
		Status:            question.StatusOpen,
		PriorityRank:      priority,
		AnswerMode:        mode,
		Options:           append([]question.Option(nil), in.Options...),
		AllowCustomAnswer: allowCustom,
		GitBranch:         strings.TrimSpace(in.GitBranch),
		AskedByActorID:    id.ActorID,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	s.questions[q.ID] = q
	return q.Clone(), nil
}

func (s *fakeQuestionService) GetQuestion(ctx context.Context, workspaceID, questionID uuid.UUID) (question.Question, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return question.Question{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	q, ok := s.questions[questionID]
	if !ok || q.WorkspaceID != workspaceID || q.DeletedAt != nil {
		return question.Question{}, errs.New(errs.ErrNotFound, "fakeQuestionService.GetQuestion", "question not found")
	}
	return q.Clone(), nil
}

func (s *fakeQuestionService) GetQuestionByIdentifier(ctx context.Context, workspaceID uuid.UUID, identifier string) (question.Question, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return question.Question{}, err
	}
	norm := strings.ToUpper(strings.TrimSpace(identifier))
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, q := range s.questions {
		if q.WorkspaceID == workspaceID && q.DeletedAt == nil && q.Identifier == norm {
			return q.Clone(), nil
		}
	}
	return question.Question{}, errs.New(errs.ErrNotFound, "fakeQuestionService.GetQuestionByIdentifier", "question not found")
}

func (s *fakeQuestionService) ListQuestions(ctx context.Context, filter question.ListQuestionsFilter) ([]question.Question, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, filter.WorkspaceID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	search := strings.ToLower(strings.TrimSpace(filter.SearchQuery))
	var out []question.Question
	for _, q := range s.questions {
		if q.WorkspaceID != filter.WorkspaceID || q.DeletedAt != nil {
			continue
		}
		if filter.ProjectID != uuid.Nil && q.ProjectID != filter.ProjectID {
			continue
		}
		if filter.ObjectiveID != nil && (q.ObjectiveID == nil || *q.ObjectiveID != *filter.ObjectiveID) {
			continue
		}
		if filter.TaskID != nil && (q.TaskID == nil || *q.TaskID != *filter.TaskID) {
			continue
		}
		if filter.Status != nil && q.Status != *filter.Status {
			continue
		}
		if filter.UnbranchedOnly && q.GitBranch != "" {
			continue
		}
		if eff := gitref.EffectiveFilter(filter.GitBranch); !filter.UnbranchedOnly && eff != "" && q.GitBranch != eff {
			continue
		}
		if search != "" {
			hay := strings.ToLower(q.Identifier + " " + q.Title + " " + q.Context + " " + q.SubmittedNote + " " + q.Answer)
			if !strings.Contains(hay, search) {
				continue
			}
		}
		out = append(out, q.Clone())
	}
	statusRank := func(st question.Status) int {
		switch st {
		case question.StatusOpen:
			return 0
		case question.StatusSubmitted:
			return 1
		case question.StatusAnswered:
			return 2
		default:
			return 3
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if statusRank(out[i].Status) != statusRank(out[j].Status) {
			return statusRank(out[i].Status) < statusRank(out[j].Status)
		}
		if out[i].PriorityRank != out[j].PriorityRank {
			return out[i].PriorityRank < out[j].PriorityRank
		}
		return out[i].SequenceNumber < out[j].SequenceNumber
	})
	if int(filter.Offset) >= len(out) {
		return nil, nil
	}
	out = out[filter.Offset:]
	if filter.Limit > 0 && len(out) > int(filter.Limit) {
		out = out[:filter.Limit]
	}
	return out, nil
}

func (s *fakeQuestionService) UpdateQuestion(ctx context.Context, in question.UpdateQuestionInput) (question.Question, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return question.Question{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.questions[in.QuestionID]
	if !ok || q.WorkspaceID != in.WorkspaceID || q.DeletedAt != nil {
		return question.Question{}, errs.New(errs.ErrNotFound, "fakeQuestionService.UpdateQuestion", "question not found")
	}
	if q.Status == question.StatusDismissed {
		return question.Question{}, errs.New(errs.ErrPreconditionFailed, "fakeQuestionService.UpdateQuestion", "dismissed question must be reopened before updating")
	}
	if in.Title != nil {
		q.Title = strings.TrimSpace(*in.Title)
	}
	if in.Context != nil {
		q.Context = strings.TrimSpace(*in.Context)
	}
	if in.PriorityRank != nil {
		q.PriorityRank = *in.PriorityRank
	}
	if in.ClearObjective {
		q.ObjectiveID = nil
	} else if in.ObjectiveID != nil {
		v := *in.ObjectiveID
		q.ObjectiveID = &v
	}
	if in.ClearTask {
		q.TaskID = nil
		q.TaskIDs = nil
	} else if in.ReplaceTaskIDs {
		q.TaskIDs = append([]uuid.UUID(nil), in.TaskIDs...)
		if len(q.TaskIDs) > 0 {
			first := q.TaskIDs[0]
			q.TaskID = &first
		} else {
			q.TaskID = nil
		}
	} else if in.TaskID != nil {
		v := *in.TaskID
		q.TaskID = &v
		q.TaskIDs = []uuid.UUID{v}
	}
	if len(in.AddTaskIDs) > 0 {
		q.TaskIDs = append(q.TaskIDs, in.AddTaskIDs...)
		if q.TaskID == nil && len(q.TaskIDs) > 0 {
			first := q.TaskIDs[0]
			q.TaskID = &first
		}
	}
	if len(in.RemoveTaskIDs) > 0 {
		rm := make(map[uuid.UUID]struct{}, len(in.RemoveTaskIDs))
		for _, id := range in.RemoveTaskIDs {
			rm[id] = struct{}{}
		}
		var kept []uuid.UUID
		for _, id := range q.TaskIDs {
			if _, drop := rm[id]; !drop {
				kept = append(kept, id)
			}
		}
		q.TaskIDs = kept
		if len(kept) > 0 {
			first := kept[0]
			q.TaskID = &first
		} else {
			q.TaskID = nil
		}
	}
	if in.AnswerMode != nil {
		q.AnswerMode = *in.AnswerMode
	}
	if in.ReplaceOptions {
		q.Options = append([]question.Option(nil), in.Options...)
	}
	if in.AllowCustomAnswer != nil {
		q.AllowCustomAnswer = *in.AllowCustomAnswer
	}
	if in.GitBranch != nil {
		q.GitBranch = strings.TrimSpace(*in.GitBranch)
	}
	q.UpdatedAt = time.Now().UTC()
	s.questions[q.ID] = q
	return q.Clone(), nil
}

func (s *fakeQuestionService) AnswerQuestion(ctx context.Context, in question.AnswerQuestionInput) (question.Question, error) {
	id, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return question.Question{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.questions[in.QuestionID]
	if !ok || q.WorkspaceID != in.WorkspaceID || q.DeletedAt != nil {
		return question.Question{}, errs.New(errs.ErrNotFound, "fakeQuestionService.AnswerQuestion", "question not found")
	}
	if q.Status == question.StatusDismissed {
		return question.Question{}, errs.New(errs.ErrPreconditionFailed, "fakeQuestionService.AnswerQuestion", "dismissed question must be reopened before answering")
	}
	now := time.Now().UTC()
	actorID := id.ActorID
	q.Status = question.StatusAnswered
	q.Answer = strings.TrimSpace(in.Answer)
	q.SelectedOptionIDs = append([]string(nil), in.SelectedOptionIDs...)
	if q.Answer == "" && len(q.SelectedOptionIDs) > 0 {
		q.Answer = strings.Join(q.SelectedOptionIDs, ", ")
	}
	q.AnsweredByActorID = &actorID
	q.AnsweredAt = &now
	q.UpdatedAt = now
	s.questions[q.ID] = q
	return q.Clone(), nil
}

func (s *fakeQuestionService) SubmitQuestion(ctx context.Context, in question.SubmitQuestionInput) (question.Question, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return question.Question{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.questions[in.QuestionID]
	if !ok || q.WorkspaceID != in.WorkspaceID || q.DeletedAt != nil {
		return question.Question{}, errs.New(errs.ErrNotFound, "fakeQuestionService.SubmitQuestion", "question not found")
	}
	if q.Status == question.StatusAnswered || q.Status == question.StatusDismissed {
		return question.Question{}, errs.New(errs.ErrPreconditionFailed, "fakeQuestionService.SubmitQuestion", "answered or dismissed question must be reopened before marking submitted")
	}
	now := time.Now().UTC()
	if q.SubmittedAt == nil {
		q.SubmittedAt = &now
	}
	q.Status = question.StatusSubmitted
	q.SubmittedNote = strings.TrimSpace(in.Note)
	q.UpdatedAt = now
	s.questions[q.ID] = q
	return q.Clone(), nil
}

func (s *fakeQuestionService) LinkExternalComment(ctx context.Context, in question.LinkExternalCommentInput) (question.Question, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return question.Question{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.questions[in.QuestionID]
	if !ok || q.WorkspaceID != in.WorkspaceID || q.DeletedAt != nil {
		return question.Question{}, errs.New(errs.ErrNotFound, "fakeQuestionService.LinkExternalComment", "question not found")
	}
	if q.Status == question.StatusAnswered || q.Status == question.StatusDismissed {
		return question.Question{}, errs.New(errs.ErrPreconditionFailed, "fakeQuestionService.LinkExternalComment", "answered or dismissed question must be reopened first")
	}
	if strings.TrimSpace(q.ExternalCommentID) != "" {
		return question.Question{}, errs.New(errs.ErrConflict, "fakeQuestionService.LinkExternalComment", "question already linked to an external comment")
	}
	now := time.Now().UTC()
	subAt := in.SubmittedAt.UTC()
	if subAt.IsZero() {
		subAt = now
	}
	q.Status = question.StatusSubmitted
	q.SubmittedAt = &subAt
	if strings.TrimSpace(in.Note) != "" {
		q.SubmittedNote = strings.TrimSpace(in.Note)
	}
	q.ExternalProvider = strings.ToLower(strings.TrimSpace(in.Provider))
	q.ExternalTaskID = strings.TrimSpace(in.ExternalTaskID)
	q.ExternalCommentID = strings.TrimSpace(in.ExternalCommentID)
	q.ExternalCommentURL = strings.TrimSpace(in.ExternalCommentURL)
	q.ExternalLastSyncedAt = &subAt
	q.UpdatedAt = now
	s.questions[q.ID] = q
	return q.Clone(), nil
}

func (s *fakeQuestionService) SyncExternalReplies(ctx context.Context, in question.SyncExternalRepliesInput) (question.Question, int, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return question.Question{}, 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.questions[in.QuestionID]
	if !ok || q.WorkspaceID != in.WorkspaceID || q.DeletedAt != nil {
		return question.Question{}, 0, errs.New(errs.ErrNotFound, "fakeQuestionService.SyncExternalReplies", "question not found")
	}
	existing := make(map[string]struct{}, len(q.ExternalReplies))
	for _, r := range q.ExternalReplies {
		existing[r.ID] = struct{}{}
	}
	newCount := 0
	for _, r := range in.Replies {
		if _, ok := existing[r.ID]; !ok {
			newCount++
		}
	}
	syncedAt := in.SyncedAt.UTC()
	if syncedAt.IsZero() {
		syncedAt = time.Now().UTC()
	}
	q.ExternalReplies = append([]question.ExternalReply(nil), in.Replies...)
	q.ExternalLastSyncedAt = &syncedAt
	q.UpdatedAt = syncedAt
	s.questions[q.ID] = q
	return q.Clone(), newCount, nil
}

func (s *fakeQuestionService) ListQuestionsWithExternalComment(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, provider string) ([]question.Question, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prov := strings.ToLower(strings.TrimSpace(provider))
	var out []question.Question
	for _, q := range s.questions {
		if q.WorkspaceID != workspaceID || q.DeletedAt != nil || q.Status != question.StatusSubmitted || q.ExternalCommentID == "" {
			continue
		}
		if projectID != nil && *projectID != uuid.Nil && q.ProjectID != *projectID {
			continue
		}
		if prov != "" && q.ExternalProvider != prov {
			continue
		}
		out = append(out, q.Clone())
	}
	return out, nil
}

func (s *fakeQuestionService) ReopenQuestion(ctx context.Context, in question.ReopenQuestionInput) (question.Question, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID); err != nil {
		return question.Question{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.questions[in.QuestionID]
	if !ok || q.WorkspaceID != in.WorkspaceID || q.DeletedAt != nil {
		return question.Question{}, errs.New(errs.ErrNotFound, "fakeQuestionService.ReopenQuestion", "question not found")
	}
	if q.Status == question.StatusOpen {
		return question.Question{}, errs.New(errs.ErrPreconditionFailed, "fakeQuestionService.ReopenQuestion", "question is already open")
	}
	if note := strings.TrimSpace(in.Note); note != "" {
		combined := "Reopened note: " + note
		if strings.TrimSpace(q.Context) != "" {
			combined = strings.TrimSpace(q.Context) + "\n\n" + combined
		}
		q.Context = combined
	}
	q.Status = question.StatusOpen
	q.Answer = ""
	q.SelectedOptionIDs = nil
	q.SubmittedAt = nil
	q.SubmittedNote = ""
	q.AnsweredByActorID = nil
	q.AnsweredAt = nil
	q.UpdatedAt = time.Now().UTC()
	s.questions[q.ID] = q
	return q.Clone(), nil
}

func (s *fakeQuestionService) DismissQuestion(ctx context.Context, in question.DismissQuestionInput) (question.Question, error) {
	id, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return question.Question{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.questions[in.QuestionID]
	if !ok || q.WorkspaceID != in.WorkspaceID || q.DeletedAt != nil {
		return question.Question{}, errs.New(errs.ErrNotFound, "fakeQuestionService.DismissQuestion", "question not found")
	}
	if q.Status == question.StatusDismissed {
		return question.Question{}, errs.New(errs.ErrPreconditionFailed, "fakeQuestionService.DismissQuestion", "question is already dismissed")
	}
	now := time.Now().UTC()
	actorID := id.ActorID
	q.Status = question.StatusDismissed
	q.Answer = strings.TrimSpace(in.Reason)
	q.AnsweredByActorID = &actorID
	q.AnsweredAt = &now
	q.UpdatedAt = now
	s.questions[q.ID] = q
	return q.Clone(), nil
}

func (s *fakeQuestionService) DeleteQuestion(ctx context.Context, workspaceID, questionID uuid.UUID) error {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.questions[questionID]
	if !ok || q.WorkspaceID != workspaceID || q.DeletedAt != nil {
		return errs.New(errs.ErrNotFound, "fakeQuestionService.DeleteQuestion", "question not found")
	}
	now := time.Now().UTC()
	q.DeletedAt = &now
	s.questions[questionID] = q
	return nil
}

func (s *fakeQuestionService) CountOpenByProject(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var count int64
	for _, q := range s.questions {
		if q.WorkspaceID == workspaceID && q.ProjectID == projectID && q.DeletedAt == nil && q.Status == question.StatusOpen {
			count++
		}
	}
	return count, nil
}

func (s *fakeQuestionService) FindSimilarQuestions(ctx context.Context, workspaceID, projectID uuid.UUID, title, _ string, _ *uuid.UUID, limit int) ([]question.SimilarQuestion, error) {
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []question.SimilarQuestion
	for _, q := range s.questions {
		if q.WorkspaceID == workspaceID && q.ProjectID == projectID && q.DeletedAt == nil && q.Status != question.StatusDismissed &&
			strings.EqualFold(q.Title, strings.TrimSpace(title)) {
			out = append(out, question.SimilarQuestion{
				ID: q.ID, Identifier: q.Identifier, Title: q.Title, Status: q.Status, Score: 1.0,
			})
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func attachAuth[T any](req *connect.Request[T], wsID, actorID uuid.UUID, handle string) *connect.Request[T] {
	req.Header().Set(connectrpc.HeaderWorkspaceID, wsID.String())
	req.Header().Set(connectrpc.HeaderActorID, actorID.String())
	req.Header().Set(connectrpc.HeaderActorKind, "agent")
	req.Header().Set(connectrpc.HeaderActorHandle, handle)
	return req
}

// TestAllConnectRPCHandlersEndToEnd verifies every ConnectRPC service handler,
// proto mapper, and tenant ownership guard end-to-end.
func TestAllConnectRPCHandlersEndToEnd(t *testing.T) {
	t.Parallel()

	wsID := uuid.New()
	foreignWSID := uuid.New()
	actorID := uuid.New()
	peerActorID := uuid.New()
	auditID := uuid.New()

	fakeAudit := &fakeAuditService{
		record: audit.Record{
			ID:           auditID,
			WorkspaceID:  wsID,
			ActorID:      actorID,
			ActorKind:    authctx.ActorKindAgent,
			ActorHandle:  "agent-alpha",
			Action:       tx.AuditActionCreate,
			ResourceType: "task",
			ResourceID:   uuid.NewString(),
			NewValues:    []byte(`{"title":"Ship handlers"}`),
			OccurredAt:   time.Now().UTC(),
		},
	}

	svcs := &fakeServiceContainer{
		wsSvc:   newFakeWorkspaceService(),
		projSvc: newFakeProjectService(),
		objSvc:  newFakeObjectiveService(),
		taskSvc: newFakeTaskService(),
		qSvc:    newFakeQuestionService(),
		exec:    &fakeCodeExecutor{},
		guide:   language.NewGuideProvider(),
		audSvc:  fakeAudit,
	}

	handlers := connectrpc.HandlerSet{
		Workspace: workspacehandler.New(nil, svcs),
		Project:   projecthandler.New(nil, svcs),
		Objective: objectivehandler.New(nil, svcs),
		Task:      taskhandler.New(nil, svcs),
		Question:  questionhandler.New(nil, svcs),
		Language:  languagehandler.New(nil, svcs),
		Audit:     audithandler.New(nil, svcs),
	}
	if err := handlers.Validate(); err != nil {
		t.Fatalf("handlers.Validate(): %v", err)
	}

	resolver := &connectrpc.HeaderIdentityResolver{
		PublicProcedures: map[string]bool{
			flowsk_language_pbconnect.LanguageServiceGetLanguageGuideProcedure:  true,
			flowsk_workspace_pbconnect.WorkspaceServiceCreateWorkspaceProcedure: true,
		},
	}

	mux := connectrpc.NewMux(
		handlers,
		connect.WithInterceptors(
			connectrpc.NewAuthContextInterceptor(resolver),
			connectrpc.NewValidationInterceptor(nil),
		),
	)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	httpClient := srv.Client()
	baseURL := srv.URL

	wsClient := flowsk_workspace_pbconnect.NewWorkspaceServiceClient(httpClient, baseURL)
	projClient := flowsk_project_pbconnect.NewProjectServiceClient(httpClient, baseURL)
	objClient := flowsk_objective_pbconnect.NewObjectiveServiceClient(httpClient, baseURL)
	taskClient := flowsk_task_pbconnect.NewTaskServiceClient(httpClient, baseURL)
	qClient := flowsk_question_pbconnect.NewQuestionServiceClient(httpClient, baseURL)
	langClient := flowsk_language_pbconnect.NewLanguageServiceClient(httpClient, baseURL)
	audClient := flowsk_audit_pbconnect.NewAuditServiceClient(httpClient, baseURL)

	ctx := context.Background()

	// 1. WorkspaceService: Create, Get, List, Update, RegisterActor, GetActor, ListActors, cross-workspace & invalid UUID checks.
	createWSResp, err := wsClient.CreateWorkspace(ctx, attachAuth(connect.NewRequest(&flowsk_workspace_pb.CreateWorkspaceRequest{
		Slug:        "acme-eng",
		Name:        "Acme Engineering",
		Description: "Core engineering workspace",
	}), wsID, actorID, "agent-alpha"))
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if createWSResp.Msg.GetWorkspace().GetId() != wsID.String() || createWSResp.Msg.GetWorkspace().GetSlug() != "acme-eng" {
		t.Fatalf("unexpected CreateWorkspace response: %+v", createWSResp.Msg.GetWorkspace())
	}

	// Public bootstrap CreateWorkspace without headers also succeeds cleanly.
	if _, err := wsClient.CreateWorkspace(ctx, connect.NewRequest(&flowsk_workspace_pb.CreateWorkspaceRequest{
		Slug: "public-bootstrap",
		Name: "Public Bootstrap",
	})); err != nil {
		t.Fatalf("public bootstrap CreateWorkspace: %v", err)
	}

	// Bad UUID on GetWorkspace -> CodeInvalidArgument.
	_, err = wsClient.GetWorkspace(ctx, attachAuth(connect.NewRequest(&flowsk_workspace_pb.GetWorkspaceRequest{
		WorkspaceId: "not-a-uuid",
	}), wsID, actorID, "agent-alpha"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad UUID GetWorkspace code = %v, want %v", connect.CodeOf(err), connect.CodeInvalidArgument)
	}

	// Cross-workspace access -> CodePermissionDenied.
	_, err = wsClient.GetWorkspace(ctx, attachAuth(connect.NewRequest(&flowsk_workspace_pb.GetWorkspaceRequest{
		WorkspaceId: foreignWSID.String(),
	}), wsID, actorID, "agent-alpha"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-workspace GetWorkspace code = %v, want %v", connect.CodeOf(err), connect.CodePermissionDenied)
	}

	// Unauthenticated GetWorkspace -> CodeUnauthenticated.
	_, err = wsClient.GetWorkspace(ctx, connect.NewRequest(&flowsk_workspace_pb.GetWorkspaceRequest{
		WorkspaceId: wsID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated GetWorkspace code = %v, want %v", connect.CodeOf(err), connect.CodeUnauthenticated)
	}

	getWSResp, err := wsClient.GetWorkspace(ctx, attachAuth(connect.NewRequest(&flowsk_workspace_pb.GetWorkspaceRequest{
		WorkspaceId: wsID.String(),
	}), wsID, actorID, "agent-alpha"))
	if err != nil || getWSResp.Msg.GetWorkspace().GetName() != "Acme Engineering" {
		t.Fatalf("GetWorkspace: err=%v resp=%+v", err, getWSResp)
	}

	updatedName := "Acme Platform"
	updWSResp, err := wsClient.UpdateWorkspace(ctx, attachAuth(connect.NewRequest(&flowsk_workspace_pb.UpdateWorkspaceRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		Name:        &updatedName,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || updWSResp.Msg.GetWorkspace().GetName() != updatedName {
		t.Fatalf("UpdateWorkspace: err=%v resp=%+v", err, updWSResp)
	}

	listWSResp, err := wsClient.ListWorkspaces(ctx, attachAuth(connect.NewRequest(&flowsk_workspace_pb.ListWorkspacesRequest{
		PageSize: 10,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(listWSResp.Msg.GetWorkspaces()) != 1 {
		t.Fatalf("ListWorkspaces: err=%v count=%d", err, len(listWSResp.Msg.GetWorkspaces()))
	}

	actorIDStr := actorID.String()
	regActorResp, err := wsClient.RegisterActor(ctx, attachAuth(connect.NewRequest(&flowsk_workspace_pb.RegisterActorRequest{
		WorkspaceId: wsID.String(),
		ActorId:     &actorIDStr,
		Kind:        flowsk_workspace_pb.ActorKind_ACTOR_KIND_AGENT,
		Handle:      "worker-bee",
		DisplayName: "Worker Bee",
		RoleTitle:   "contributor",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || regActorResp.Msg.GetActor().GetHandle() != "worker-bee" {
		t.Fatalf("RegisterActor: err=%v resp=%+v", err, regActorResp)
	}

	registeredActorID := regActorResp.Msg.GetActor().GetId()
	getActorResp, err := wsClient.GetActor(ctx, attachAuth(connect.NewRequest(&flowsk_workspace_pb.GetActorRequest{
		WorkspaceId:   wsID.String(),
		TargetActorId: registeredActorID,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || getActorResp.Msg.GetActor().GetDisplayName() != "Worker Bee" {
		t.Fatalf("GetActor: err=%v resp=%+v", err, getActorResp)
	}

	listActorsResp, err := wsClient.ListActors(ctx, attachAuth(connect.NewRequest(&flowsk_workspace_pb.ListActorsRequest{
		WorkspaceId: wsID.String(),
		KindFilter:  flowsk_workspace_pb.ActorKind_ACTOR_KIND_AGENT,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(listActorsResp.Msg.GetActors()) != 1 {
		t.Fatalf("ListActors: err=%v count=%d", err, len(listActorsResp.Msg.GetActors()))
	}

	// 2. ProjectService: Create, Get, GetBySlug, List, Update, WorkflowStates, Labels, Archive, Delete.
	createProjResp, err := projClient.CreateProject(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.CreateProjectRequest{
		WorkspaceId:               wsID.String(),
		ActorId:                   actorID.String(),
		KeyPrefix:                 "FLW",
		Slug:                      "flowsk-core",
		Name:                      "Flowsk Core",
		Description:               "Core Flowsk engine",
		SeedDefaultWorkflowStates: true,
	}), wsID, actorID, "agent-alpha"))
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	projectID := uuid.MustParse(createProjResp.Msg.GetProject().GetId())
	if len(createProjResp.Msg.GetWorkflowStates()) < 6 {
		t.Fatalf("expected seeded workflow states, got %d", len(createProjResp.Msg.GetWorkflowStates()))
	}

	if _, err := projClient.GetProject(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.GetProjectRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
	}), wsID, actorID, "agent-alpha")); err != nil {
		t.Fatalf("GetProject: %v", err)
	}

	slugProjResp, err := projClient.GetProjectBySlug(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.GetProjectBySlugRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		Slug:        "flowsk-core",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || slugProjResp.Msg.GetProject().GetId() != projectID.String() {
		t.Fatalf("GetProjectBySlug: err=%v resp=%+v", err, slugProjResp)
	}

	statesResp, err := projClient.ListWorkflowStates(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.ListWorkflowStatesRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(statesResp.Msg.GetWorkflowStates()) < 6 {
		t.Fatalf("ListWorkflowStates: err=%v states=%+v", err, statesResp)
	}
	var doneStateID string
	for _, st := range statesResp.Msg.GetWorkflowStates() {
		if st.GetCategory() == flowsk_project_pb.WorkflowStateCategory_WORKFLOW_STATE_CATEGORY_COMPLETED {
			doneStateID = st.GetId()
		}
	}
	if doneStateID == "" {
		t.Fatal("expected COMPLETED canonical workflow state in ListWorkflowStates")
	}

	createdStateResp, err := projClient.CreateWorkflowState(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.CreateWorkflowStateRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Name:        "QA Verification",
		Category:    flowsk_project_pb.WorkflowStateCategory_WORKFLOW_STATE_CATEGORY_STARTED,
		ColorHex:    "#22C55E",
		Position:    5,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || createdStateResp.Msg.GetWorkflowState().GetName() != "QA Verification" {
		t.Fatalf("CreateWorkflowState: err=%v resp=%+v", err, createdStateResp)
	}

	renamedState := "Security Review"
	updStateResp, err := projClient.UpdateWorkflowState(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.UpdateWorkflowStateRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		ProjectId:       projectID.String(),
		WorkflowStateId: createdStateResp.Msg.GetWorkflowState().GetId(),
		Name:            &renamedState,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || updStateResp.Msg.GetWorkflowState().GetName() != renamedState {
		t.Fatalf("UpdateWorkflowState: err=%v resp=%+v", err, updStateResp)
	}

	lblResp, err := projClient.CreateLabel(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.CreateLabelRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Name:        "security",
		ColorHex:    "#EF4444",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || lblResp.Msg.GetLabel().GetName() != "security" {
		t.Fatalf("CreateLabel: err=%v resp=%+v", err, lblResp)
	}

	listLblResp, err := projClient.ListLabels(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.ListLabelsRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(listLblResp.Msg.GetLabels()) != 1 {
		t.Fatalf("ListLabels: err=%v count=%d", err, len(listLblResp.Msg.GetLabels()))
	}

	if _, err := projClient.DeleteLabel(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.DeleteLabelRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		LabelId:     lblResp.Msg.GetLabel().GetId(),
	}), wsID, actorID, "agent-alpha")); err != nil {
		t.Fatalf("DeleteLabel: %v", err)
	}

	// 3. ObjectiveService: Create, Get, List, Update, Close, Delete.
	targetDate := timestamppb.New(time.Now().UTC().Add(7 * 24 * time.Hour))
	createObjResp, err := objClient.CreateObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.CreateObjectiveRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		ProjectId:       projectID.String(),
		Kind:            flowsk_objective_pb.ObjectiveKind_OBJECTIVE_KIND_MILESTONE,
		Status:          flowsk_objective_pb.ObjectiveStatus_OBJECTIVE_STATUS_ACTIVE,
		Title:           "Ship Transport v1",
		Description:     "Deliver ConnectRPC and MCP transports",
		SuccessCriteria: "All tests green\nZero lint issues",
		TargetDate:      targetDate,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || createObjResp.Msg.GetObjective().GetTitle() != "Ship Transport v1" {
		t.Fatalf("CreateObjective: err=%v resp=%+v", err, createObjResp)
	}
	objectiveID := uuid.MustParse(createObjResp.Msg.GetObjective().GetId())

	if _, err := objClient.GetObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.GetObjectiveRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ObjectiveId: objectiveID.String(),
	}), wsID, actorID, "agent-alpha")); err != nil {
		t.Fatalf("GetObjective: %v", err)
	}

	projFilterStr := projectID.String()
	listObjResp, err := objClient.ListObjectives(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.ListObjectivesRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   &projFilterStr,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(listObjResp.Msg.GetObjectives()) != 1 {
		t.Fatalf("ListObjectives: err=%v count=%d", err, len(listObjResp.Msg.GetObjectives()))
	}

	newObjTitle := "Ship Transport v1.1"
	if _, err := objClient.UpdateObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.UpdateObjectiveRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ObjectiveId: objectiveID.String(),
		Title:       &newObjTitle,
	}), wsID, actorID, "agent-alpha")); err != nil {
		t.Fatalf("UpdateObjective: %v", err)
	}

	closeObjResp, err := objClient.CloseObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.CloseObjectiveRequest{
		WorkspaceId:       wsID.String(),
		ActorId:           actorID.String(),
		ObjectiveId:       objectiveID.String(),
		TerminalStatus:    flowsk_objective_pb.ObjectiveStatus_OBJECTIVE_STATUS_ACHIEVED,
		ResolutionSummary: "Completed ahead of schedule",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || closeObjResp.Msg.GetObjective().GetStatus() != flowsk_objective_pb.ObjectiveStatus_OBJECTIVE_STATUS_ACHIEVED {
		t.Fatalf("CloseObjective: err=%v resp=%+v", err, closeObjResp)
	}

	// 4. TaskService: Create, Get, GetByIdentifier, List, Update, Claim + ErrLeaseHeld, Release, Relations, Comments, Queue, Digest, Transition, Delete.
	objIDStr := objectiveID.String()
	createTask1Resp, err := taskClient.CreateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
		WorkspaceId:        wsID.String(),
		ActorId:            actorID.String(),
		ProjectId:          projectID.String(),
		Kind:               flowsk_task_pb.TaskKind_TASK_KIND_FEATURE,
		Priority:           flowsk_task_pb.TaskPriority_TASK_PRIORITY_URGENT,
		Title:              "Implement ConnectRPC handlers",
		Description:        "Wire all 6 services",
		AcceptanceCriteria: "100% test pass",
		ObjectiveId:        &objIDStr,
	}), wsID, actorID, "agent-alpha"))
	if err != nil {
		t.Fatalf("CreateTask 1: %v", err)
	}
	task1ID := uuid.MustParse(createTask1Resp.Msg.GetTask().GetId())

	createTask2Resp, err := taskClient.CreateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Kind:        flowsk_task_pb.TaskKind_TASK_KIND_TASK,
		Priority:    flowsk_task_pb.TaskPriority_TASK_PRIORITY_HIGH,
		Title:       "Implement MCP server",
	}), wsID, actorID, "agent-alpha"))
	if err != nil {
		t.Fatalf("CreateTask 2: %v", err)
	}
	task2ID := uuid.MustParse(createTask2Resp.Msg.GetTask().GetId())

	byKeyResp, err := taskClient.GetTaskByIdentifier(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.GetTaskByIdentifierRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		Identifier:  "FLW-1",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || byKeyResp.Msg.GetTask().GetId() != task1ID.String() {
		t.Fatalf("GetTaskByIdentifier: err=%v resp=%+v", err, byKeyResp)
	}

	listTasksResp, err := taskClient.ListTasks(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   &projFilterStr,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(listTasksResp.Msg.GetTasks()) != 2 {
		t.Fatalf("ListTasks: err=%v count=%d", err, len(listTasksResp.Msg.GetTasks()))
	}

	// AddTaskRelation self-loop -> CodeInvalidArgument.
	_, err = taskClient.AddTaskRelation(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.AddTaskRelationRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		SourceTaskId: task1ID.String(),
		TargetTaskId: task1ID.String(),
		RelationType: flowsk_task_pb.TaskRelationType_TASK_RELATION_TYPE_BLOCKS,
	}), wsID, actorID, "agent-alpha"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("self-loop AddTaskRelation code = %v, want %v", connect.CodeOf(err), connect.CodeInvalidArgument)
	}

	relResp, err := taskClient.AddTaskRelation(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.AddTaskRelationRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		SourceTaskId: task1ID.String(),
		TargetTaskId: task2ID.String(),
		RelationType: flowsk_task_pb.TaskRelationType_TASK_RELATION_TYPE_BLOCKS,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || relResp.Msg.GetRelation().GetRelationType() != flowsk_task_pb.TaskRelationType_TASK_RELATION_TYPE_BLOCKS {
		t.Fatalf("AddTaskRelation: err=%v resp=%+v", err, relResp)
	}

	getTaskResp, err := taskClient.GetTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.GetTaskRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		TaskId:      task1ID.String(),
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(getTaskResp.Msg.GetRelations()) != 1 {
		t.Fatalf("GetTask with relations: err=%v rels=%d", err, len(getTaskResp.Msg.GetRelations()))
	}

	// ClaimTask by actorID succeeds; competing ClaimTask by peerActorID fails with CodeFailedPrecondition!
	claimResp, err := taskClient.ClaimTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ClaimTaskRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		TaskId:          task1ID.String(),
		LeaseTtlSeconds: 1800,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || claimResp.Msg.GetTask().GetClaimedByActorId() != actorID.String() {
		t.Fatalf("ClaimTask: err=%v resp=%+v", err, claimResp)
	}

	_, err = taskClient.ClaimTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ClaimTaskRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         peerActorID.String(),
		TaskId:          task1ID.String(),
		LeaseTtlSeconds: 1800,
	}), wsID, peerActorID, "agent-beta"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("competing ClaimTask code = %v, want %v (err=%v)", connect.CodeOf(err), connect.CodeFailedPrecondition, err)
	}

	queueResp, err := taskClient.GetAgentWorkQueue(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.GetAgentWorkQueueRequest{
		WorkspaceId:            wsID.String(),
		ActorId:                actorID.String(),
		ProjectId:              &projFilterStr,
		MaxItems:               10,
		IncludeClaimedByCaller: true,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(queueResp.Msg.GetReadyTasks()) != 1 || len(queueResp.Msg.GetClaimedByCaller()) != 1 {
		t.Fatalf("GetAgentWorkQueue: err=%v ready=%d claimed=%d", err, len(queueResp.Msg.GetReadyTasks()), len(queueResp.Msg.GetClaimedByCaller()))
	}

	digestResp, err := taskClient.GetProjectDigest(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.GetProjectDigestRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
	}), wsID, actorID, "agent-alpha"))
	if err != nil || digestResp.Msg.GetDigest().GetTotalTasks() != 2 {
		t.Fatalf("GetProjectDigest: err=%v digest=%+v", err, digestResp)
	}

	commentResp, err := taskClient.AddTaskComment(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.AddTaskCommentRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		TaskId:      task1ID.String(),
		Kind:        flowsk_task_pb.TaskCommentKind_TASK_COMMENT_KIND_HANDOFF,
		Body:        "Handlers verified with race detector.",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || commentResp.Msg.GetComment().GetKind() != flowsk_task_pb.TaskCommentKind_TASK_COMMENT_KIND_HANDOFF {
		t.Fatalf("AddTaskComment: err=%v resp=%+v", err, commentResp)
	}

	listCommentsResp, err := taskClient.ListTaskComments(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ListTaskCommentsRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		TaskId:      task1ID.String(),
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(listCommentsResp.Msg.GetComments()) != 1 {
		t.Fatalf("ListTaskComments: err=%v count=%d", err, len(listCommentsResp.Msg.GetComments()))
	}

	decisionCommentResp, err := taskClient.AddTaskComment(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.AddTaskCommentRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		TaskId:      task1ID.String(),
		Kind:        flowsk_task_pb.TaskCommentKind_TASK_COMMENT_KIND_DECISION,
		Body:        "Selected ConnectRPC unary handlers for question lifecycle.",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || decisionCommentResp.Msg.GetComment().GetKind() != flowsk_task_pb.TaskCommentKind_TASK_COMMENT_KIND_DECISION {
		t.Fatalf("AddTaskComment(DECISION): err=%v resp=%+v", err, decisionCommentResp)
	}

	listDecisionsResp, err := taskClient.ListTaskComments(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ListTaskCommentsRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		TaskId:      task1ID.String(),
		KindFilter:  flowsk_task_pb.TaskCommentKind_TASK_COMMENT_KIND_DECISION,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(listDecisionsResp.Msg.GetComments()) != 1 || listDecisionsResp.Msg.GetComments()[0].GetKind() != flowsk_task_pb.TaskCommentKind_TASK_COMMENT_KIND_DECISION {
		t.Fatalf("ListTaskComments(DECISION): err=%v resp=%+v", err, listDecisionsResp)
	}

	transResp, err := taskClient.TransitionTaskState(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.TransitionTaskStateRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		TaskId:          task1ID.String(),
		WorkflowStateId: doneStateID,
		ResolutionNote:  "Shipped",
		ReleaseClaim:    true,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || transResp.Msg.GetTask().GetStateCategory() != flowsk_project_pb.WorkflowStateCategory_WORKFLOW_STATE_CATEGORY_COMPLETED {
		t.Fatalf("TransitionTaskState: err=%v resp=%+v", err, transResp)
	}

	if _, err := taskClient.RemoveTaskRelation(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.RemoveTaskRelationRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		RelationId:  relResp.Msg.GetRelation().GetId(),
	}), wsID, actorID, "agent-alpha")); err != nil {
		t.Fatalf("RemoveTaskRelation: %v", err)
	}

	if _, err := taskClient.DeleteTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.DeleteTaskRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		TaskId:      task2ID.String(),
	}), wsID, actorID, "agent-alpha")); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}

	// 5. LanguageService: GetLanguageGuide (public & auth), ListLanguageExamples, ValidateScript, ExecuteScript (Code Mode JS).
	guideResp, err := langClient.GetLanguageGuide(ctx, connect.NewRequest(&flowsk_language_pb.GetLanguageGuideRequest{
		Density: flowsk_language_pb.OutputDensity_OUTPUT_DENSITY_STANDARD,
	}))
	if err != nil || !strings.Contains(guideResp.Msg.GetMarkdownSpec(), "Cloudflare Code Mode") {
		t.Fatalf("GetLanguageGuide: err=%v specLen=%d", err, len(guideResp.Msg.GetMarkdownSpec()))
	}

	examplesResp, err := langClient.ListLanguageExamples(ctx, attachAuth(connect.NewRequest(&flowsk_language_pb.ListLanguageExamplesRequest{}), wsID, actorID, "agent-alpha"))
	if err != nil || len(examplesResp.Msg.GetExamples()) == 0 {
		t.Fatalf("ListLanguageExamples: err=%v count=%d", err, len(examplesResp.Msg.GetExamples()))
	}

	valOKResp, err := langClient.ValidateScript(ctx, attachAuth(connect.NewRequest(&flowsk_language_pb.ValidateScriptRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		Script:      `const t = flowsk.tasks.create({ title: "Valid JS" }); return t.key;`,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || !valOKResp.Msg.GetValid() || valOKResp.Msg.GetStatementCount() != 1 {
		t.Fatalf("ValidateScript (valid): err=%v resp=%+v", err, valOKResp)
	}

	valBadResp, err := langClient.ValidateScript(ctx, attachAuth(connect.NewRequest(&flowsk_language_pb.ValidateScriptRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		Script:      "const = ;",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || valBadResp.Msg.GetValid() || len(valBadResp.Msg.GetDiagnostics()) == 0 {
		t.Fatalf("ValidateScript (invalid): err=%v resp=%+v", err, valBadResp)
	}

	execResp, err := langClient.ExecuteScript(ctx, attachAuth(connect.NewRequest(&flowsk_language_pb.ExecuteScriptRequest{
		WorkspaceId:      wsID.String(),
		ActorId:          actorID.String(),
		DefaultProjectId: &projFilterStr,
		Script:           `const t1 = flowsk.tasks.create({ title: "Batch task" }); return t1;`,
		Mode:             flowsk_language_pb.ExecutionMode_EXECUTION_MODE_ATOMIC_COMMIT,
		OutputDensity:    flowsk_language_pb.OutputDensity_OUTPUT_DENSITY_MINIMAL_TOKENS,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || !execResp.Msg.GetCommitted() || !strings.Contains(execResp.Msg.GetCompactOutput(), "FLW-99") {
		t.Fatalf("ExecuteScript: err=%v resp=%+v", err, execResp)
	}

	// 6. AuditService: ListAuditEvents and GetAuditEvent.
	listAudResp, err := audClient.ListAuditEvents(ctx, attachAuth(connect.NewRequest(&flowsk_audit_pb.ListAuditEventsRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		ActionFilter: flowsk_audit_pb.AuditAction_AUDIT_ACTION_CREATE,
		PageSize:     20,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(listAudResp.Msg.GetEvents()) != 1 {
		t.Fatalf("ListAuditEvents: err=%v count=%d", err, len(listAudResp.Msg.GetEvents()))
	}

	getAudResp, err := audClient.GetAuditEvent(ctx, attachAuth(connect.NewRequest(&flowsk_audit_pb.GetAuditEventRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		AuditEventId: auditID.String(),
	}), wsID, actorID, "agent-alpha"))
	if err != nil || getAudResp.Msg.GetEvent().GetId() != auditID.String() {
		t.Fatalf("GetAuditEvent: err=%v resp=%+v", err, getAudResp)
	}

	// 7. QuestionService: Create, Get, List, Update, Answer, Reopen, Dismiss, Delete.
	qRank1 := int32(1)
	task1IDStr := task1ID.String()
	createQResp, err := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		ProjectId:    projectID.String(),
		ObjectiveId:  &objIDStr,
		TaskId:       &task1IDStr,
		Title:        "Should QuestionService expose SSE notifications?",
		Context:      "Need live Web UI refresh on answers.",
		PriorityRank: &qRank1,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || createQResp.Msg.GetQuestion().GetIdentifier() != "FLW-Q1" {
		t.Fatalf("CreateQuestion: err=%v resp=%+v", err, createQResp)
	}
	qID := createQResp.Msg.GetQuestion().GetId()

	getQResp, err := qClient.GetQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.GetQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  qID,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || getQResp.Msg.GetQuestion().GetStatus() != flowsk_question_pb.QuestionStatus_QUESTION_STATUS_OPEN {
		t.Fatalf("GetQuestion: err=%v resp=%+v", err, getQResp)
	}

	listQResp, err := qClient.ListQuestions(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ListQuestionsRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		ProjectId:    &projFilterStr,
		StatusFilter: flowsk_question_pb.QuestionStatus_QUESTION_STATUS_OPEN,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || len(listQResp.Msg.GetQuestions()) != 1 {
		t.Fatalf("ListQuestions: err=%v count=%d", err, len(listQResp.Msg.GetQuestions()))
	}

	updQTitle := "Should QuestionService emit SSE mutation events?"
	updQResp, err := qClient.UpdateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.UpdateQuestionRequest{
		WorkspaceId:    wsID.String(),
		ActorId:        actorID.String(),
		QuestionId:     qID,
		Title:          &updQTitle,
		ClearObjective: true,
	}), wsID, actorID, "agent-alpha"))
	if err != nil || updQResp.Msg.GetQuestion().GetTitle() != updQTitle || updQResp.Msg.GetQuestion().ObjectiveId != nil {
		t.Fatalf("UpdateQuestion: err=%v resp=%+v", err, updQResp)
	}

	ansQResp, err := qClient.AnswerQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.AnswerQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  qID,
		Answer:      "Yes, emit SSE events for every mutating QuestionService RPC.",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || ansQResp.Msg.GetQuestion().GetStatus() != flowsk_question_pb.QuestionStatus_QUESTION_STATUS_ANSWERED {
		t.Fatalf("AnswerQuestion: err=%v resp=%+v", err, ansQResp)
	}

	reopenQResp, err := qClient.ReopenQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ReopenQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  qID,
		Note:        "Confirm payload fields",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || reopenQResp.Msg.GetQuestion().GetStatus() != flowsk_question_pb.QuestionStatus_QUESTION_STATUS_OPEN {
		t.Fatalf("ReopenQuestion: err=%v resp=%+v", err, reopenQResp)
	}

	dismissQResp, err := qClient.DismissQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.DismissQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  qID,
		Reason:      "Superseded by ADR-12",
	}), wsID, actorID, "agent-alpha"))
	if err != nil || dismissQResp.Msg.GetQuestion().GetStatus() != flowsk_question_pb.QuestionStatus_QUESTION_STATUS_DISMISSED {
		t.Fatalf("DismissQuestion: err=%v resp=%+v", err, dismissQResp)
	}

	if _, err := qClient.DeleteQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.DeleteQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  qID,
	}), wsID, actorID, "agent-alpha")); err != nil {
		t.Fatalf("DeleteQuestion: %v", err)
	}

	// Archive & Delete cleanup paths.
	archProjResp, err := projClient.ArchiveProject(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.ArchiveProjectRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
	}), wsID, actorID, "agent-alpha"))
	if err != nil || archProjResp.Msg.GetProject().GetStatus() != flowsk_project_pb.ProjectStatus_PROJECT_STATUS_ARCHIVED {
		t.Fatalf("ArchiveProject: err=%v resp=%+v", err, archProjResp)
	}

	if _, err := objClient.DeleteObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.DeleteObjectiveRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ObjectiveId: objectiveID.String(),
	}), wsID, actorID, "agent-alpha")); err != nil {
		t.Fatalf("DeleteObjective: %v", err)
	}

	if _, err := projClient.DeleteProject(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.DeleteProjectRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
	}), wsID, actorID, "agent-alpha")); err != nil {
		t.Fatalf("DeleteProject: %v", err)
	}

	if _, err := wsClient.DeleteWorkspace(ctx, attachAuth(connect.NewRequest(&flowsk_workspace_pb.DeleteWorkspaceRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
	}), wsID, actorID, "agent-alpha")); err != nil {
		t.Fatalf("DeleteWorkspace: %v", err)
	}
}

func TestHandlersHardening_TagsPaginationFiltersAndBindingsOwnership(t *testing.T) {
	t.Parallel()

	wsID := uuid.New()
	foreignWSID := uuid.New()
	actorID := uuid.New()

	fakeTasks := newFakeTaskService()
	fakeAudit := &fakeAuditService{
		records: []audit.Record{
			{ID: uuid.New(), WorkspaceID: wsID, ActorID: actorID, ActorKind: authctx.ActorKindAgent, ActorHandle: "a1", Action: tx.AuditActionCreate, ResourceType: "task", ResourceID: "1", OccurredAt: time.Now().UTC()},
			{ID: uuid.New(), WorkspaceID: wsID, ActorID: actorID, ActorKind: authctx.ActorKindAgent, ActorHandle: "a1", Action: tx.AuditActionUpdate, ResourceType: "task", ResourceID: "2", OccurredAt: time.Now().UTC()},
			{ID: uuid.New(), WorkspaceID: wsID, ActorID: actorID, ActorKind: authctx.ActorKindAgent, ActorHandle: "a1", Action: tx.AuditActionTransition, ResourceType: "task", ResourceID: "3", OccurredAt: time.Now().UTC()},
		},
	}

	svcs := &fakeServiceContainer{
		wsSvc:   newFakeWorkspaceService(),
		projSvc: newFakeProjectService(),
		objSvc:  newFakeObjectiveService(),
		taskSvc: fakeTasks,
		qSvc:    newFakeQuestionService(),
		exec:    &fakeCodeExecutor{},
		guide:   language.NewGuideProvider(),
		audSvc:  fakeAudit,
	}

	mux := connectrpc.NewMux(
		connectrpc.HandlerSet{
			Workspace: workspacehandler.New(nil, svcs),
			Project:   projecthandler.New(nil, svcs),
			Objective: objectivehandler.New(nil, svcs),
			Task:      taskhandler.New(nil, svcs),
			Question:  questionhandler.New(nil, svcs),
			Language:  languagehandler.New(nil, svcs),
			Audit:     audithandler.New(nil, svcs),
		},
		connect.WithInterceptors(connectrpc.NewAuthContextInterceptor(nil)),
	)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	projClient := flowsk_project_pbconnect.NewProjectServiceClient(srv.Client(), srv.URL)
	objClient := flowsk_objective_pbconnect.NewObjectiveServiceClient(srv.Client(), srv.URL)
	taskClient := flowsk_task_pbconnect.NewTaskServiceClient(srv.Client(), srv.URL)
	langClient := flowsk_language_pbconnect.NewLanguageServiceClient(srv.Client(), srv.URL)
	audClient := flowsk_audit_pbconnect.NewAuditServiceClient(srv.Client(), srv.URL)

	ctx := context.Background()

	// 1. Project bindings require workspace ownership and ListProjects filters archived BEFORE pagination.
	_, err := projClient.BindSubproject(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.BindSubprojectRequest{
		WorkspaceId:     foreignWSID.String(),
		ActorId:         actorID.String(),
		ParentProjectId: uuid.NewString(),
		ChildProjectId:  uuid.NewString(),
	}), wsID, actorID, "agent"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign BindSubproject code = %v, want PermissionDenied", connect.CodeOf(err))
	}
	_, err = projClient.UnbindSubproject(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.UnbindSubprojectRequest{
		WorkspaceId:     foreignWSID.String(),
		ActorId:         actorID.String(),
		ParentProjectId: uuid.NewString(),
		ChildProjectId:  uuid.NewString(),
	}), wsID, actorID, "agent"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign UnbindSubproject code = %v, want PermissionDenied", connect.CodeOf(err))
	}
	_, err = projClient.ListProjectBindings(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.ListProjectBindingsRequest{
		WorkspaceId: foreignWSID.String(),
		ActorId:     actorID.String(),
	}), wsID, actorID, "agent"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("foreign ListProjectBindings code = %v, want PermissionDenied", connect.CodeOf(err))
	}

	// Create 2 archived projects sorting lexicographically first ("a-arch-1", "a-arch-2") + 3 active projects.
	for i, spec := range []struct {
		slug     string
		archived bool
	}{
		{"a-arch-1", true},
		{"a-arch-2", true},
		{"b-active-1", false},
		{"b-active-2", false},
		{"b-active-3", false},
	} {
		st := flowsk_project_pb.ProjectStatus_PROJECT_STATUS_ACTIVE
		if spec.archived {
			st = flowsk_project_pb.ProjectStatus_PROJECT_STATUS_ARCHIVED
		}
		if _, err := projClient.CreateProject(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.CreateProjectRequest{
			WorkspaceId: wsID.String(),
			ActorId:     actorID.String(),
			KeyPrefix:   fmt.Sprintf("P%d", i),
			Slug:        spec.slug,
			Name:        spec.slug,
			Status:      st,
		}), wsID, actorID, "agent")); err != nil {
			t.Fatalf("CreateProject %s: %v", spec.slug, err)
		}
	}

	projPage1, err := projClient.ListProjects(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.ListProjectsRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		IncludeArchived: false,
		PageSize:        2,
	}), wsID, actorID, "agent"))
	if err != nil {
		t.Fatalf("ListProjects page 1: %v", err)
	}
	if len(projPage1.Msg.GetProjects()) != 2 || projPage1.Msg.GetNextPageToken() != "2" {
		t.Fatalf("ListProjects page 1 got %d items token=%q, want 2 items token=2", len(projPage1.Msg.GetProjects()), projPage1.Msg.GetNextPageToken())
	}
	projPage2, err := projClient.ListProjects(ctx, attachAuth(connect.NewRequest(&flowsk_project_pb.ListProjectsRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		IncludeArchived: false,
		PageSize:        2,
		PageToken:       projPage1.Msg.GetNextPageToken(),
	}), wsID, actorID, "agent"))
	if err != nil || len(projPage2.Msg.GetProjects()) != 1 || projPage2.Msg.GetNextPageToken() != "" {
		t.Fatalf("ListProjects page 2: err=%v count=%d token=%q", err, len(projPage2.Msg.GetProjects()), projPage2.Msg.GetNextPageToken())
	}

	mainProjectID := uuid.MustParse(projPage1.Msg.GetProjects()[0].GetId())

	// 2. Objectives: ClearTargetDate & ListObjectives NextPageToken.
	due := timestamppb.New(time.Now().UTC().Add(48 * time.Hour))
	var firstObjID string
	for i := 0; i < 3; i++ {
		resp, err := objClient.CreateObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.CreateObjectiveRequest{
			WorkspaceId: wsID.String(),
			ActorId:     actorID.String(),
			ProjectId:   mainProjectID.String(),
			Kind:        flowsk_objective_pb.ObjectiveKind_OBJECTIVE_KIND_GOAL,
			Title:       fmt.Sprintf("Goal %d", i),
			TargetDate:  due,
		}), wsID, actorID, "agent"))
		if err != nil {
			t.Fatalf("CreateObjective %d: %v", i, err)
		}
		if i == 0 {
			firstObjID = resp.Msg.GetObjective().GetId()
		}
	}

	updObjResp, err := objClient.UpdateObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.UpdateObjectiveRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		ObjectiveId:     firstObjID,
		ClearTargetDate: true,
	}), wsID, actorID, "agent"))
	if err != nil || updObjResp.Msg.GetObjective().GetTargetDate() != nil {
		t.Fatalf("ClearTargetDate failed: err=%v targetDate=%v", err, updObjResp.Msg.GetObjective().GetTargetDate())
	}

	objPage1, err := objClient.ListObjectives(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.ListObjectivesRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		PageSize:    2,
	}), wsID, actorID, "agent"))
	if err != nil || len(objPage1.Msg.GetObjectives()) != 2 || objPage1.Msg.GetNextPageToken() != "2" {
		t.Fatalf("ListObjectives page 1: err=%v count=%d token=%q", err, len(objPage1.Msg.GetObjectives()), objPage1.Msg.GetNextPageToken())
	}

	// 3. Tasks: Tags + LabelIds separation, workflow_state_id filter, >200 pagination, ReleaseTaskClaim Force.
	labelUUID := uuid.NewString()
	doneStateID := connectrpc.WorkflowStateIDForStatus(mainProjectID, task.StatusDone).String()
	todoStateID := connectrpc.WorkflowStateIDForStatus(mainProjectID, task.StatusReady).String()

	createdTaskResp, err := taskClient.CreateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		ProjectId:       mainProjectID.String(),
		Title:           "Tagged task",
		WorkflowStateId: &doneStateID,
		Tags:            []string{"security", "backend"},
		LabelIds:        []string{labelUUID},
	}), wsID, actorID, "agent"))
	if err != nil {
		t.Fatalf("CreateTask with tags: %v", err)
	}
	gotTask := createdTaskResp.Msg.GetTask()
	if len(gotTask.GetTags()) != 3 || len(gotTask.GetLabelIds()) != 1 || gotTask.GetLabelIds()[0] != labelUUID {
		t.Fatalf("unexpected tags/label_ids split: tags=%v label_ids=%v", gotTask.GetTags(), gotTask.GetLabelIds())
	}

	updTaskResp, err := taskClient.UpdateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.UpdateTaskRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		TaskId:      gotTask.GetId(),
		Tags:        []string{"hardened"},
		ReplaceTags: true,
	}), wsID, actorID, "agent"))
	if err != nil || len(updTaskResp.Msg.GetTask().GetTags()) != 1 || len(updTaskResp.Msg.GetTask().GetLabelIds()) != 0 {
		t.Fatalf("UpdateTask ReplaceTags: err=%v task=%+v", err, updTaskResp.Msg.GetTask())
	}

	// Create 205 additional Todo tasks so total tasks > 200.
	for i := 0; i < 205; i++ {
		if _, err := taskClient.CreateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
			WorkspaceId:     wsID.String(),
			ActorId:         actorID.String(),
			ProjectId:       mainProjectID.String(),
			Title:           fmt.Sprintf("Todo %03d", i),
			WorkflowStateId: &todoStateID,
		}), wsID, actorID, "agent")); err != nil {
			t.Fatalf("CreateTask bulk %d: %v", i, err)
		}
	}

	projIDStr := mainProjectID.String()
	doneTasksResp, err := taskClient.ListTasks(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		ProjectId:       &projIDStr,
		WorkflowStateId: &doneStateID,
	}), wsID, actorID, "agent"))
	if err != nil || len(doneTasksResp.Msg.GetTasks()) != 1 || doneTasksResp.Msg.GetTasks()[0].GetId() != gotTask.GetId() {
		t.Fatalf("ListTasks by workflow_state_id(done): err=%v count=%d", err, len(doneTasksResp.Msg.GetTasks()))
	}

	pageBeyond200, err := taskClient.ListTasks(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   &projIDStr,
		PageSize:    200,
		PageToken:   "200",
	}), wsID, actorID, "agent"))
	if err != nil || len(pageBeyond200.Msg.GetTasks()) != 6 {
		t.Fatalf("ListTasks page beyond 200: err=%v count=%d, want 6", err, len(pageBeyond200.Msg.GetTasks()))
	}

	if _, err := taskClient.ReleaseTaskClaim(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ReleaseTaskClaimRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		TaskId:      gotTask.GetId(),
		Force:       true,
	}), wsID, actorID, "agent")); err != nil {
		t.Fatalf("ReleaseTaskClaim(Force=true): %v", err)
	}
	fakeTasks.mu.RLock()
	gotForce := fakeTasks.lastReleaseTask.Force
	fakeTasks.mu.RUnlock()
	if !gotForce {
		t.Fatal("expected ReleaseTaskClaim Force=true to propagate to ReleaseTaskInput.Force")
	}

	// 4. LanguageService: 0-mutation script reports StatementsExecuted == 0.
	readOnlyExec, err := langClient.ExecuteScript(ctx, attachAuth(connect.NewRequest(&flowsk_language_pb.ExecuteScriptRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		Script:      "return flowsk.board();",
	}), wsID, actorID, "agent"))
	if err != nil || readOnlyExec.Msg.GetStatementsExecuted() != 0 {
		t.Fatalf("expected StatementsExecuted=0 for read-only script, got err=%v count=%d", err, readOnlyExec.Msg.GetStatementsExecuted())
	}

	// 5. AuditService: ListAuditEvents populates NextPageToken.
	audPage1, err := audClient.ListAuditEvents(ctx, attachAuth(connect.NewRequest(&flowsk_audit_pb.ListAuditEventsRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		PageSize:    2,
	}), wsID, actorID, "agent"))
	if err != nil || len(audPage1.Msg.GetEvents()) != 2 || audPage1.Msg.GetNextPageToken() != "2" {
		t.Fatalf("ListAuditEvents page 1: err=%v count=%d token=%q", err, len(audPage1.Msg.GetEvents()), audPage1.Msg.GetNextPageToken())
	}
	audPage2, err := audClient.ListAuditEvents(ctx, attachAuth(connect.NewRequest(&flowsk_audit_pb.ListAuditEventsRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		PageSize:    2,
		PageToken:   audPage1.Msg.GetNextPageToken(),
	}), wsID, actorID, "agent"))
	if err != nil || len(audPage2.Msg.GetEvents()) != 1 || audPage2.Msg.GetNextPageToken() != "" {
		t.Fatalf("ListAuditEvents page 2: err=%v count=%d token=%q", err, len(audPage2.Msg.GetEvents()), audPage2.Msg.GetNextPageToken())
	}
}

// TestQuestionServiceHandler_AllRPCsPreconditionsAndOwnership verifies all 8
// QuestionService RPCs, pagination, filtering, validation, preconditions, and
// cross-workspace tenant denial.
func TestQuestionServiceHandler_AllRPCsPreconditionsAndOwnership(t *testing.T) {
	t.Parallel()

	wsID := uuid.New()
	foreignWSID := uuid.New()
	actorID := uuid.New()
	projectID := uuid.New()
	objectiveID := uuid.New()
	taskID := uuid.New()

	svcs := &fakeServiceContainer{
		qSvc: newFakeQuestionService(),
	}
	mux := connectrpc.NewMux(
		connectrpc.HandlerSet{
			Question: questionhandler.New(nil, svcs),
		},
		connect.WithInterceptors(connectrpc.NewAuthContextInterceptor(nil)),
	)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	qClient := flowsk_question_pbconnect.NewQuestionServiceClient(srv.Client(), srv.URL)
	ctx := context.Background()

	// 1. Create 3 questions (two in projectID, one linked to objectiveID & taskID).
	objIDStr := objectiveID.String()
	taskIDStr := taskID.String()
	rank1 := int32(1)
	rank3 := int32(3)

	q1Resp, err := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		ProjectId:    projectID.String(),
		ObjectiveId:  &objIDStr,
		TaskId:       &taskIDStr,
		Title:        "First question",
		Context:      "Auth boundary check",
		PriorityRank: &rank1,
	}), wsID, actorID, "q-agent"))
	if err != nil {
		t.Fatalf("CreateQuestion 1: %v", err)
	}
	q1 := q1Resp.Msg.GetQuestion()
	if q1.GetPriorityRank() != 1 || q1.GetStatus() != flowsk_question_pb.QuestionStatus_QUESTION_STATUS_OPEN {
		t.Fatalf("unexpected q1: %+v", q1)
	}

	q2Resp, err := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Title:       "Second question",
	}), wsID, actorID, "q-agent"))
	if err != nil {
		t.Fatalf("CreateQuestion 2: %v", err)
	}
	if q2Resp.Msg.GetQuestion().GetPriorityRank() != 2 {
		t.Fatalf("expected default priority_rank=2, got %d", q2Resp.Msg.GetQuestion().GetPriorityRank())
	}

	q3Resp, err := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		ProjectId:    projectID.String(),
		Title:        "Third question",
		Context:      "Pagination target",
		PriorityRank: &rank3,
	}), wsID, actorID, "q-agent"))
	if err != nil {
		t.Fatalf("CreateQuestion 3: %v", err)
	}

	// 2. Cross-workspace denial across all RPCs.
	for name, call := range map[string]func() error{
		"CreateQuestion": func() error {
			_, e := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
				WorkspaceId: foreignWSID.String(),
				ActorId:     actorID.String(),
				ProjectId:   projectID.String(),
				Title:       "Foreign",
			}), wsID, actorID, "q-agent"))
			return e
		},
		"GetQuestion": func() error {
			_, e := qClient.GetQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.GetQuestionRequest{
				WorkspaceId: foreignWSID.String(),
				ActorId:     actorID.String(),
				QuestionId:  q1.GetId(),
			}), wsID, actorID, "q-agent"))
			return e
		},
		"ListQuestions": func() error {
			_, e := qClient.ListQuestions(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ListQuestionsRequest{
				WorkspaceId: foreignWSID.String(),
				ActorId:     actorID.String(),
			}), wsID, actorID, "q-agent"))
			return e
		},
		"UpdateQuestion": func() error {
			newT := "Nope"
			_, e := qClient.UpdateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.UpdateQuestionRequest{
				WorkspaceId: foreignWSID.String(),
				ActorId:     actorID.String(),
				QuestionId:  q1.GetId(),
				Title:       &newT,
			}), wsID, actorID, "q-agent"))
			return e
		},
		"AnswerQuestion": func() error {
			_, e := qClient.AnswerQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.AnswerQuestionRequest{
				WorkspaceId: foreignWSID.String(),
				ActorId:     actorID.String(),
				QuestionId:  q1.GetId(),
				Answer:      "No",
			}), wsID, actorID, "q-agent"))
			return e
		},
		"SubmitQuestion": func() error {
			_, e := qClient.SubmitQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.SubmitQuestionRequest{
				WorkspaceId: foreignWSID.String(),
				ActorId:     actorID.String(),
				QuestionId:  q1.GetId(),
				Note:        "ClickUp #1",
			}), wsID, actorID, "q-agent"))
			return e
		},
		"ReopenQuestion": func() error {
			_, e := qClient.ReopenQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ReopenQuestionRequest{
				WorkspaceId: foreignWSID.String(),
				ActorId:     actorID.String(),
				QuestionId:  q1.GetId(),
			}), wsID, actorID, "q-agent"))
			return e
		},
		"DismissQuestion": func() error {
			_, e := qClient.DismissQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.DismissQuestionRequest{
				WorkspaceId: foreignWSID.String(),
				ActorId:     actorID.String(),
				QuestionId:  q1.GetId(),
			}), wsID, actorID, "q-agent"))
			return e
		},
		"DeleteQuestion": func() error {
			_, e := qClient.DeleteQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.DeleteQuestionRequest{
				WorkspaceId: foreignWSID.String(),
				ActorId:     actorID.String(),
				QuestionId:  q1.GetId(),
			}), wsID, actorID, "q-agent"))
			return e
		},
	} {
		if err := call(); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("foreign %s code = %v, want %v (err=%v)", name, connect.CodeOf(err), connect.CodePermissionDenied, err)
		}
	}

	// 3. ListQuestions pagination and filtering.
	page1, err := qClient.ListQuestions(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ListQuestionsRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		PageSize:    2,
	}), wsID, actorID, "q-agent"))
	if err != nil || len(page1.Msg.GetQuestions()) != 2 || page1.Msg.GetNextPageToken() != "2" {
		t.Fatalf("ListQuestions page 1: err=%v count=%d token=%q", err, len(page1.Msg.GetQuestions()), page1.Msg.GetNextPageToken())
	}
	page2, err := qClient.ListQuestions(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ListQuestionsRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		PageSize:    2,
		PageToken:   page1.Msg.GetNextPageToken(),
	}), wsID, actorID, "q-agent"))
	if err != nil || len(page2.Msg.GetQuestions()) != 1 || page2.Msg.GetNextPageToken() != "" {
		t.Fatalf("ListQuestions page 2: err=%v count=%d token=%q", err, len(page2.Msg.GetQuestions()), page2.Msg.GetNextPageToken())
	}

	filteredResp, err := qClient.ListQuestions(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ListQuestionsRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ObjectiveId: &objIDStr,
		TaskId:      &taskIDStr,
		SearchQuery: "auth boundary",
	}), wsID, actorID, "q-agent"))
	if err != nil || len(filteredResp.Msg.GetQuestions()) != 1 || filteredResp.Msg.GetQuestions()[0].GetId() != q1.GetId() {
		t.Fatalf("ListQuestions filtered: err=%v resp=%+v", err, filteredResp)
	}

	// 4. Inline validation errors.
	_, err = qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Title:       "   ",
	}), wsID, actorID, "q-agent"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty title CreateQuestion code = %v, want InvalidArgument", connect.CodeOf(err))
	}

	_, err = qClient.UpdateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.UpdateQuestionRequest{
		WorkspaceId:    wsID.String(),
		ActorId:        actorID.String(),
		QuestionId:     q1.GetId(),
		ObjectiveId:    &objIDStr,
		ClearObjective: true,
	}), wsID, actorID, "q-agent"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("conflicting objective update code = %v, want InvalidArgument", connect.CodeOf(err))
	}

	_, err = qClient.AnswerQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.AnswerQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q1.GetId(),
		Answer:      "   ",
	}), wsID, actorID, "q-agent"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty answer code = %v, want InvalidArgument", connect.CodeOf(err))
	}

	// 5. Lifecycle precondition checks.
	// Reopen an already OPEN question -> FailedPrecondition.
	_, err = qClient.ReopenQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ReopenQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q1.GetId(),
	}), wsID, actorID, "q-agent"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("ReopenQuestion on OPEN code = %v, want FailedPrecondition", connect.CodeOf(err))
	}

	// Dismiss q1 -> subsequent Dismiss, Answer, Update fail with FailedPrecondition.
	if _, err := qClient.DismissQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.DismissQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q1.GetId(),
		Reason:      "Out of scope",
	}), wsID, actorID, "q-agent")); err != nil {
		t.Fatalf("DismissQuestion: %v", err)
	}

	_, err = qClient.DismissQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.DismissQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q1.GetId(),
	}), wsID, actorID, "q-agent"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("DismissQuestion on DISMISSED code = %v, want FailedPrecondition", connect.CodeOf(err))
	}

	_, err = qClient.AnswerQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.AnswerQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q1.GetId(),
		Answer:      "Too late",
	}), wsID, actorID, "q-agent"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("AnswerQuestion on DISMISSED code = %v, want FailedPrecondition", connect.CodeOf(err))
	}

	newTitle := "Cannot update dismissed"
	_, err = qClient.UpdateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.UpdateQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q1.GetId(),
		Title:       &newTitle,
	}), wsID, actorID, "q-agent"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("UpdateQuestion on DISMISSED code = %v, want FailedPrecondition", connect.CodeOf(err))
	}

	// Reopen q1, answer it, filter ListQuestions by ANSWERED, then delete q3 and verify NotFound.
	if _, err := qClient.ReopenQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ReopenQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q1.GetId(),
		Note:        "Back in scope",
	}), wsID, actorID, "q-agent")); err != nil {
		t.Fatalf("ReopenQuestion after dismiss: %v", err)
	}

	ansResp, err := qClient.AnswerQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.AnswerQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q1.GetId(),
		Answer:      "Enforce strict workspace ownership.",
	}), wsID, actorID, "q-agent"))
	if err != nil || ansResp.Msg.GetQuestion().GetAnsweredByActorId() != actorID.String() {
		t.Fatalf("AnswerQuestion after reopen: err=%v resp=%+v", err, ansResp)
	}

	answeredList, err := qClient.ListQuestions(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ListQuestionsRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		StatusFilter: flowsk_question_pb.QuestionStatus_QUESTION_STATUS_ANSWERED,
	}), wsID, actorID, "q-agent"))
	if err != nil || len(answeredList.Msg.GetQuestions()) != 1 || answeredList.Msg.GetQuestions()[0].GetId() != q1.GetId() {
		t.Fatalf("ListQuestions(ANSWERED): err=%v resp=%+v", err, answeredList)
	}

	delResp, err := qClient.DeleteQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.DeleteQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q3Resp.Msg.GetQuestion().GetId(),
	}), wsID, actorID, "q-agent"))
	if err != nil || delResp.Msg.GetDeletedQuestionId() != q3Resp.Msg.GetQuestion().GetId() {
		t.Fatalf("DeleteQuestion: err=%v resp=%+v", err, delResp)
	}

	_, err = qClient.GetQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.GetQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q3Resp.Msg.GetQuestion().GetId(),
	}), wsID, actorID, "q-agent"))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetQuestion after delete code = %v, want NotFound", connect.CodeOf(err))
	}
}

// TestTaskServiceHandler_UpdateTaskExternalMetadataAndAcknowledgeDrift verifies that
// TaskService.UpdateTask propagates external_provider, external_url, external_status,
// and acknowledge_external_drift cleanly through taskhandler to task.Service.
func TestTaskServiceHandler_UpdateTaskExternalMetadataAndAcknowledgeDrift(t *testing.T) {
	t.Parallel()

	wsID := uuid.New()
	actorID := uuid.New()
	projectID := uuid.New()

	fakeTasks := newFakeTaskService()
	svcs := &fakeServiceContainer{
		taskSvc: fakeTasks,
	}
	mux := connectrpc.NewMux(
		connectrpc.HandlerSet{
			Task: taskhandler.New(nil, svcs),
		},
		connect.WithInterceptors(connectrpc.NewAuthContextInterceptor(nil)),
	)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	taskClient := flowsk_task_pbconnect.NewTaskServiceClient(srv.Client(), srv.URL)
	ctx := context.Background()

	createdResp, err := taskClient.CreateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Title:       "Sync external fields via UpdateTask",
		ExternalId:  "CU-869xyz",
	}), wsID, actorID, "sync-agent"))
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	taskID := uuid.MustParse(createdResp.Msg.GetTask().GetId())

	authCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: wsID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindAgent,
		Handle:      "sync-agent",
	})
	drifted := true
	if _, err := fakeTasks.SyncTaskExternalMetadata(authCtx, task.SyncTaskExternalMetadataInput{
		WorkspaceID:             wsID,
		TaskID:                  taskID,
		ExternalUpstreamDrifted: &drifted,
	}); err != nil {
		t.Fatalf("SyncTaskExternalMetadata: %v", err)
	}

	extProvider := "clickup"
	extURL := "https://app.clickup.com/t/869xyz"
	extStatus := "in progress"
	updResp, err := taskClient.UpdateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.UpdateTaskRequest{
		WorkspaceId:      wsID.String(),
		ActorId:          actorID.String(),
		TaskId:           taskID.String(),
		ExternalProvider: &extProvider,
		ExternalUrl:      &extURL,
		ExternalStatus:   &extStatus,
	}), wsID, actorID, "sync-agent"))
	if err != nil {
		t.Fatalf("UpdateTask external metadata: %v", err)
	}
	got := updResp.Msg.GetTask()
	if got.GetExternalProvider() != extProvider || got.GetExternalUrl() != extURL || got.GetExternalStatus() != extStatus {
		t.Fatalf("unexpected external metadata after UpdateTask: provider=%q url=%q status=%q",
			got.GetExternalProvider(), got.GetExternalUrl(), got.GetExternalStatus())
	}
	if !got.GetExternalUpstreamDrifted() {
		t.Fatal("expected external_upstream_drifted to remain true before acknowledge_external_drift")
	}

	ackResp, err := taskClient.UpdateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.UpdateTaskRequest{
		WorkspaceId:              wsID.String(),
		ActorId:                  actorID.String(),
		TaskId:                   taskID.String(),
		AcknowledgeExternalDrift: true,
	}), wsID, actorID, "sync-agent"))
	if err != nil {
		t.Fatalf("UpdateTask acknowledge_external_drift: %v", err)
	}
	acked := ackResp.Msg.GetTask()
	if acked.GetExternalUpstreamDrifted() {
		t.Fatal("expected external_upstream_drifted to be cleared when acknowledge_external_drift is true")
	}
	if acked.GetExternalProvider() != extProvider || acked.GetExternalUrl() != extURL || acked.GetExternalStatus() != extStatus {
		t.Fatalf("expected existing external metadata to be preserved on drift acknowledgement: %+v", acked)
	}
}

func TestQuestionServiceHandler_V2ModesMultiTaskAndDedup(t *testing.T) {
	t.Parallel()
	wsID := uuid.New()
	actorID := uuid.New()
	projectID := uuid.New()
	t1 := uuid.New()
	t2 := uuid.New()
	t3 := uuid.New()

	svcs := &fakeServiceContainer{qSvc: newFakeQuestionService()}
	mux := connectrpc.NewMux(
		connectrpc.HandlerSet{Question: questionhandler.New(nil, svcs)},
		connect.WithInterceptors(connectrpc.NewAuthContextInterceptor(nil)),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	qClient := flowsk_question_pbconnect.NewQuestionServiceClient(srv.Client(), srv.URL)
	ctx := context.Background()
	allowCustom := false
	createResp, err := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId:       wsID.String(),
		ActorId:           actorID.String(),
		ProjectId:         projectID.String(),
		TaskIds:           []string{t1.String(), t2.String()},
		Title:             "Choose retry backoff mode",
		AnswerMode:        flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_SINGLE_SELECT,
		Options: []*flowsk_question_pb.QuestionOption{
			{Id: "exp", Label: "Exponential", Recommended: true},
			{Id: "lin", Label: "Linear"},
		},
		AllowCustomAnswer: &allowCustom,
	}), wsID, actorID, "rpc-agent"))
	if err != nil {
		t.Fatalf("CreateQuestion v2: %v", err)
	}
	q := createResp.Msg.GetQuestion()
	if q.GetAnswerMode() != flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_SINGLE_SELECT ||
		len(q.GetTaskIds()) != 2 || len(q.GetOptions()) != 2 || q.GetAllowCustomAnswer() {
		t.Fatalf("unexpected v2 question proto: %+v", q)
	}

	// Duplicate without force returns CodeAlreadyExists.
	_, dupErr := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Title:       "Choose retry backoff mode",
	}), wsID, actorID, "rpc-agent"))
	if connect.CodeOf(dupErr) != connect.CodeAlreadyExists {
		t.Fatalf("expected CodeAlreadyExists for duplicate, got %v", dupErr)
	}

	// Force=true bypasses duplicate check.
	if _, err := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Title:       "Choose retry backoff mode",
		Force:       true,
	}), wsID, actorID, "rpc-agent")); err != nil {
		t.Fatalf("CreateQuestion force=true failed: %v", err)
	}

	// Option-only answer succeeds without requiring non-empty answer string.
	ansResp, err := qClient.AnswerQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.AnswerQuestionRequest{
		WorkspaceId:       wsID.String(),
		ActorId:           actorID.String(),
		QuestionId:        q.GetId(),
		SelectedOptionIds: []string{"exp"},
	}), wsID, actorID, "rpc-agent"))
	if err != nil {
		t.Fatalf("AnswerQuestion option-only failed: %v", err)
	}
	if len(ansResp.Msg.GetQuestion().GetSelectedOptionIds()) != 1 || ansResp.Msg.GetQuestion().GetSelectedOptionIds()[0] != "exp" {
		t.Fatalf("unexpected selected_option_ids: %+v", ansResp.Msg.GetQuestion().GetSelectedOptionIds())
	}

	// Add/remove task IDs via UpdateQuestion.
	updResp, err := qClient.UpdateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.UpdateQuestionRequest{
		WorkspaceId:   wsID.String(),
		ActorId:       actorID.String(),
		QuestionId:    q.GetId(),
		AddTaskIds:    []string{t3.String()},
		RemoveTaskIds: []string{t1.String()},
	}), wsID, actorID, "rpc-agent"))
	if err != nil {
		t.Fatalf("UpdateQuestion add/remove task_ids: %v", err)
	}
	if len(updResp.Msg.GetQuestion().GetTaskIds()) != 2 || updResp.Msg.GetQuestion().GetTaskIds()[1] != t3.String() {
		t.Fatalf("unexpected task_ids after update: %+v", updResp.Msg.GetQuestion().GetTaskIds())
	}

	// Submit lifecycle on a fresh question: open -> submitted -> filter -> reopen -> submitted -> answer -> reject submit.
	subQResp, err := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Title:       "Confirm external ClickUp SLA window",
	}), wsID, actorID, "rpc-agent"))
	if err != nil {
		t.Fatalf("CreateQuestion for submit lifecycle: %v", err)
	}
	subQID := subQResp.Msg.GetQuestion().GetId()
	submitted, err := qClient.SubmitQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.SubmitQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  subQID,
		Note:        "Posted in ClickUp #CU-99",
	}), wsID, actorID, "rpc-agent"))
	if err != nil {
		t.Fatalf("SubmitQuestion RPC failed: %v", err)
	}
	if submitted.Msg.GetQuestion().GetStatus() != flowsk_question_pb.QuestionStatus_QUESTION_STATUS_SUBMITTED ||
		submitted.Msg.GetQuestion().GetSubmittedNote() != "Posted in ClickUp #CU-99" ||
		submitted.Msg.GetQuestion().GetSubmittedAt() == nil {
		t.Fatalf("unexpected SubmitQuestion response: %+v", submitted.Msg.GetQuestion())
	}
	filteredSub, err := qClient.ListQuestions(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ListQuestionsRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		StatusFilter: flowsk_question_pb.QuestionStatus_QUESTION_STATUS_SUBMITTED,
	}), wsID, actorID, "rpc-agent"))
	if err != nil || len(filteredSub.Msg.GetQuestions()) != 1 || filteredSub.Msg.GetQuestions()[0].GetId() != subQID {
		t.Fatalf("ListQuestions(SUBMITTED): err=%v resp=%+v", err, filteredSub)
	}
	reopenedSub, err := qClient.ReopenQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ReopenQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  subQID,
	}), wsID, actorID, "rpc-agent"))
	if err != nil || reopenedSub.Msg.GetQuestion().GetSubmittedAt() != nil || reopenedSub.Msg.GetQuestion().GetSubmittedNote() != "" {
		t.Fatalf("ReopenQuestion should clear submitted metadata: err=%v q=%+v", err, reopenedSub.Msg.GetQuestion())
	}
	if _, err := qClient.SubmitQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.SubmitQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		QuestionId:  q.GetId(),
		Note:        "already answered",
	}), wsID, actorID, "rpc-agent")); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("SubmitQuestion on ANSWERED code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
}

func TestBranchScopedRPC_RoundTripAndValidation(t *testing.T) {
	t.Parallel()
	wsID := uuid.New()
	actorID := uuid.New()
	projectID := uuid.New()

	objSvc := newFakeObjectiveService()
	taskSvc := newFakeTaskService()
	taskSvc.objSvc = objSvc
	qSvc := newFakeQuestionService()
	exec := &fakeCodeExecutor{}

	svcs := &fakeServiceContainer{
		objSvc:  objSvc,
		taskSvc: taskSvc,
		qSvc:    qSvc,
		exec:    exec,
	}
	mux := connectrpc.NewMux(
		connectrpc.HandlerSet{
			Objective: objectivehandler.New(nil, svcs),
			Task:      taskhandler.New(nil, svcs),
			Question:  questionhandler.New(nil, svcs),
			Language:  languagehandler.New(nil, svcs),
		},
		connect.WithInterceptors(connectrpc.NewAuthContextInterceptor(nil)),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	objClient := flowsk_objective_pbconnect.NewObjectiveServiceClient(srv.Client(), srv.URL)
	taskClient := flowsk_task_pbconnect.NewTaskServiceClient(srv.Client(), srv.URL)
	qClient := flowsk_question_pbconnect.NewQuestionServiceClient(srv.Client(), srv.URL)
	langClient := flowsk_language_pbconnect.NewLanguageServiceClient(srv.Client(), srv.URL)
	ctx := context.Background()

	strPtr := func(s string) *string { return &s }

	// 1. Objectives: create, filter (branch/none/unassigned/all/*/main), update, conflict, clear.
	objAResp, err := objClient.CreateObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.CreateObjectiveRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Kind:        flowsk_objective_pb.ObjectiveKind_OBJECTIVE_KIND_GOAL,
		Title:       "Alpha Goal",
		GitBranch:   "feat/alpha",
	}), wsID, actorID, "agent-1"))
	if err != nil || objAResp.Msg.GetObjective().GetGitBranch() != "feat/alpha" {
		t.Fatalf("CreateObjective(feat/alpha): err=%v obj=%+v", err, objAResp)
	}
	objAID := objAResp.Msg.GetObjective().GetId()

	if _, err := objClient.CreateObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.CreateObjectiveRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Kind:        flowsk_objective_pb.ObjectiveKind_OBJECTIVE_KIND_GOAL,
		Title:       "Unbranched Goal",
	}), wsID, actorID, "agent-1")); err != nil {
		t.Fatalf("CreateObjective(unbranched): %v", err)
	}

	for _, tc := range []struct {
		filter string
		want   int
	}{
		{"feat/alpha", 1},
		{"none", 1},
		{"unassigned", 1},
		{"all", 2},
		{"*", 2},
		{"main", 2},
	} {
		listResp, lErr := objClient.ListObjectives(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.ListObjectivesRequest{
			WorkspaceId:     wsID.String(),
			ActorId:         actorID.String(),
			GitBranchFilter: strPtr(tc.filter),
		}), wsID, actorID, "agent-1"))
		if lErr != nil || len(listResp.Msg.GetObjectives()) != tc.want {
			t.Fatalf("ListObjectives(%q) len=%d err=%v, want %d", tc.filter, len(listResp.Msg.GetObjectives()), lErr, tc.want)
		}
	}

	if _, err := objClient.UpdateObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.UpdateObjectiveRequest{
		WorkspaceId:    wsID.String(),
		ActorId:        actorID.String(),
		ObjectiveId:    objAID,
		GitBranch:      strPtr("feat/conflict"),
		ClearGitBranch: true,
	}), wsID, actorID, "agent-1")); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("UpdateObjective conflicting git_branch code=%v, want InvalidArgument", connect.CodeOf(err))
	}

	objUpd, err := objClient.UpdateObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.UpdateObjectiveRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ObjectiveId: objAID,
		GitBranch:   strPtr("feat/alpha-v2"),
	}), wsID, actorID, "agent-1"))
	if err != nil || objUpd.Msg.GetObjective().GetGitBranch() != "feat/alpha-v2" {
		t.Fatalf("UpdateObjective replace git_branch: err=%v obj=%+v", err, objUpd)
	}

	// 2. Tasks: explicit + inherited branch filtering on ListTasks, GetAgentWorkQueue, GetProjectDigest.
	tInherited, err := taskClient.CreateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		ObjectiveId: strPtr(objAID),
		Title:       "Inherited branch task",
	}), wsID, actorID, "agent-1"))
	if err != nil {
		t.Fatalf("CreateTask inherited: %v", err)
	}
	tExplicit, err := taskClient.CreateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Title:       "Explicit branch task",
		GitBranch:   "feat/beta",
	}), wsID, actorID, "agent-1"))
	if err != nil || tExplicit.Msg.GetTask().GetGitBranch() != "feat/beta" {
		t.Fatalf("CreateTask explicit: err=%v task=%+v", err, tExplicit)
	}
	if _, err := taskClient.CreateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Title:       "Unbranched task",
	}), wsID, actorID, "agent-1")); err != nil {
		t.Fatalf("CreateTask unbranched: %v", err)
	}

	listAlpha, err := taskClient.ListTasks(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		GitBranchFilter: strPtr("feat/alpha-v2"),
	}), wsID, actorID, "agent-1"))
	if err != nil || len(listAlpha.Msg.GetTasks()) != 1 || listAlpha.Msg.GetTasks()[0].GetId() != tInherited.Msg.GetTask().GetId() {
		t.Fatalf("ListTasks(feat/alpha-v2): err=%v tasks=%+v", err, listAlpha.Msg.GetTasks())
	}
	listNone, err := taskClient.ListTasks(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		GitBranchFilter: strPtr("none"),
	}), wsID, actorID, "agent-1"))
	if err != nil || len(listNone.Msg.GetTasks()) != 1 || listNone.Msg.GetTasks()[0].GetTitle() != "Unbranched task" {
		t.Fatalf("ListTasks(none): err=%v tasks=%+v", err, listNone.Msg.GetTasks())
	}

	// Claim tExplicit on feat/beta to verify GetAgentWorkQueue filters both ready and claimed_by_caller.
	if _, err := taskClient.ClaimTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ClaimTaskRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		TaskId:      tExplicit.Msg.GetTask().GetId(),
	}), wsID, actorID, "agent-1")); err != nil {
		t.Fatalf("ClaimTask explicit: %v", err)
	}
	qAlpha, err := taskClient.GetAgentWorkQueue(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.GetAgentWorkQueueRequest{
		WorkspaceId:            wsID.String(),
		ActorId:                actorID.String(),
		IncludeClaimedByCaller: true,
		GitBranchFilter:        strPtr("feat/alpha-v2"),
	}), wsID, actorID, "agent-1"))
	if err != nil || len(qAlpha.Msg.GetReadyTasks()) != 1 || len(qAlpha.Msg.GetClaimedByCaller()) != 0 {
		t.Fatalf("GetAgentWorkQueue(feat/alpha-v2): err=%v ready=%d claimed=%d", err, len(qAlpha.Msg.GetReadyTasks()), len(qAlpha.Msg.GetClaimedByCaller()))
	}
	qBeta, err := taskClient.GetAgentWorkQueue(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.GetAgentWorkQueueRequest{
		WorkspaceId:            wsID.String(),
		ActorId:                actorID.String(),
		IncludeClaimedByCaller: true,
		GitBranchFilter:        strPtr("feat/beta"),
	}), wsID, actorID, "agent-1"))
	if err != nil || len(qBeta.Msg.GetReadyTasks()) != 0 || len(qBeta.Msg.GetClaimedByCaller()) != 1 {
		t.Fatalf("GetAgentWorkQueue(feat/beta): err=%v ready=%d claimed=%d", err, len(qBeta.Msg.GetReadyTasks()), len(qBeta.Msg.GetClaimedByCaller()))
	}

	digestBeta, err := taskClient.GetProjectDigest(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.GetProjectDigestRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		ProjectId:       projectID.String(),
		GitBranchFilter: strPtr("feat/beta"),
	}), wsID, actorID, "agent-1"))
	if err != nil || digestBeta.Msg.GetDigest().GetTotalTasks() != 1 {
		t.Fatalf("GetProjectDigest(feat/beta): err=%v total=%d", err, digestBeta.Msg.GetDigest().GetTotalTasks())
	}
	if _, err := taskClient.GetProjectDigest(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.GetProjectDigestRequest{
		WorkspaceId:     wsID.String(),
		ActorId:         actorID.String(),
		ProjectId:       projectID.String(),
		GitBranchFilter: strPtr("none"),
	}), wsID, actorID, "agent-1")); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("GetProjectDigest(none) code=%v, want InvalidArgument", connect.CodeOf(err))
	}

	if _, err := taskClient.UpdateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.UpdateTaskRequest{
		WorkspaceId:    wsID.String(),
		ActorId:        actorID.String(),
		TaskId:         tExplicit.Msg.GetTask().GetId(),
		GitBranch:      strPtr("feat/conflict"),
		ClearGitBranch: true,
	}), wsID, actorID, "agent-1")); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("UpdateTask conflicting git_branch code=%v, want InvalidArgument", connect.CodeOf(err))
	}
	clearedTask, err := taskClient.UpdateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.UpdateTaskRequest{
		WorkspaceId:    wsID.String(),
		ActorId:        actorID.String(),
		TaskId:         tExplicit.Msg.GetTask().GetId(),
		ClearGitBranch: true,
	}), wsID, actorID, "agent-1"))
	if err != nil || clearedTask.Msg.GetTask().GetGitBranch() != "" {
		t.Fatalf("UpdateTask clear_git_branch: err=%v branch=%q", err, clearedTask.Msg.GetTask().GetGitBranch())
	}

	clearedObj, err := objClient.UpdateObjective(ctx, attachAuth(connect.NewRequest(&flowsk_objective_pb.UpdateObjectiveRequest{
		WorkspaceId:    wsID.String(),
		ActorId:        actorID.String(),
		ObjectiveId:    objAID,
		ClearGitBranch: true,
	}), wsID, actorID, "agent-1"))
	if err != nil || clearedObj.Msg.GetObjective().GetGitBranch() != "" {
		t.Fatalf("UpdateObjective clear_git_branch: err=%v branch=%q", err, clearedObj.Msg.GetObjective().GetGitBranch())
	}

	// 3. Questions: create, list (branch/none/unassigned/all/*), update, conflict, clear.
	qResp, err := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Title:       "Alpha question?",
		GitBranch:   "feat/alpha",
	}), wsID, actorID, "agent-1"))
	if err != nil || qResp.Msg.GetQuestion().GetGitBranch() != "feat/alpha" {
		t.Fatalf("CreateQuestion(feat/alpha): err=%v q=%+v", err, qResp)
	}
	qID := qResp.Msg.GetQuestion().GetId()
	if _, err := qClient.CreateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		ProjectId:   projectID.String(),
		Title:       "Unbranched question?",
	}), wsID, actorID, "agent-1")); err != nil {
		t.Fatalf("CreateQuestion(unbranched): %v", err)
	}
	for _, tc := range []struct {
		filter string
		want   int
	}{
		{"feat/alpha", 1},
		{"none", 1},
		{"unassigned", 1},
		{"all", 2},
		{"*", 2},
	} {
		listQ, lErr := qClient.ListQuestions(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.ListQuestionsRequest{
			WorkspaceId:     wsID.String(),
			ActorId:         actorID.String(),
			GitBranchFilter: strPtr(tc.filter),
		}), wsID, actorID, "agent-1"))
		if lErr != nil || len(listQ.Msg.GetQuestions()) != tc.want {
			t.Fatalf("ListQuestions(%q) len=%d err=%v, want %d", tc.filter, len(listQ.Msg.GetQuestions()), lErr, tc.want)
		}
	}
	if _, err := qClient.UpdateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.UpdateQuestionRequest{
		WorkspaceId:    wsID.String(),
		ActorId:        actorID.String(),
		QuestionId:     qID,
		GitBranch:      strPtr("feat/conflict"),
		ClearGitBranch: true,
	}), wsID, actorID, "agent-1")); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("UpdateQuestion conflicting git_branch code=%v, want InvalidArgument", connect.CodeOf(err))
	}
	clearedQ, err := qClient.UpdateQuestion(ctx, attachAuth(connect.NewRequest(&flowsk_question_pb.UpdateQuestionRequest{
		WorkspaceId:    wsID.String(),
		ActorId:        actorID.String(),
		QuestionId:     qID,
		ClearGitBranch: true,
	}), wsID, actorID, "agent-1"))
	if err != nil || clearedQ.Msg.GetQuestion().GetGitBranch() != "" {
		t.Fatalf("UpdateQuestion clear_git_branch: err=%v branch=%q", err, clearedQ.Msg.GetQuestion().GetGitBranch())
	}

	// 4. LanguageService: ExecuteScript forwards default_git_branch into ExecuteInput.DefaultBranch.
	if _, err := langClient.ExecuteScript(ctx, attachAuth(connect.NewRequest(&flowsk_language_pb.ExecuteScriptRequest{
		WorkspaceId:      wsID.String(),
		ActorId:          actorID.String(),
		Script:           `return flowsk.branch();`,
		DefaultGitBranch: strPtr("feat/alpha"),
	}), wsID, actorID, "agent-1")); err != nil {
		t.Fatalf("ExecuteScript with default_git_branch: %v", err)
	}
	exec.mu.Lock()
	gotDefaultBranch := exec.lastInput.DefaultBranch
	exec.mu.Unlock()
	if gotDefaultBranch != "feat/alpha" {
		t.Fatalf("ExecuteScript forwarded DefaultBranch=%q, want %q", gotDefaultBranch, "feat/alpha")
	}
}

func TestListTasksReturnsActiveRelations(t *testing.T) {
	t.Parallel()
	wsID := uuid.New()
	actorID := uuid.New()
	projID := uuid.New()

	taskSvc := newFakeTaskService()
	svcs := &fakeServiceContainer{taskSvc: taskSvc}
	mux := connectrpc.NewMux(
		connectrpc.HandlerSet{
			Task: taskhandler.New(nil, svcs),
		},
		connect.WithInterceptors(connectrpc.NewAuthContextInterceptor(nil)),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	ctx := context.Background()
	taskClient := flowsk_task_pbconnect.NewTaskServiceClient(srv.Client(), srv.URL)
	createTask := func(title string) string {
		t.Helper()
		resp, err := taskClient.CreateTask(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
			WorkspaceId: wsID.String(),
			ActorId:     actorID.String(),
			ProjectId:   projID.String(),
			Kind:        flowsk_task_pb.TaskKind_TASK_KIND_TASK,
			Priority:    flowsk_task_pb.TaskPriority_TASK_PRIORITY_HIGH,
			Title:       title,
		}), wsID, actorID, "agent-1"))
		if err != nil {
			t.Fatalf("CreateTask(%q): %v", title, err)
		}
		return resp.Msg.GetTask().GetId()
	}

	taskA := createTask("Task A")
	taskB := createTask("Task B")
	taskC := createTask("Task C")

	if _, err := taskClient.AddTaskRelation(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.AddTaskRelationRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		SourceTaskId: taskA,
		TargetTaskId: taskB,
		RelationType: flowsk_task_pb.TaskRelationType_TASK_RELATION_TYPE_BLOCKS,
	}), wsID, actorID, "agent-1")); err != nil {
		t.Fatalf("AddTaskRelation(A->B): %v", err)
	}
	if _, err := taskClient.AddTaskRelation(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.AddTaskRelationRequest{
		WorkspaceId:  wsID.String(),
		ActorId:      actorID.String(),
		SourceTaskId: taskB,
		TargetTaskId: taskC,
		RelationType: flowsk_task_pb.TaskRelationType_TASK_RELATION_TYPE_RELATES_TO,
	}), wsID, actorID, "agent-1")); err != nil {
		t.Fatalf("AddTaskRelation(B->C): %v", err)
	}

	// Unfiltered ListTasks returns all active workspace relations touching returned tasks.
	allResp, err := taskClient.ListTasks(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		PageSize:    50,
	}), wsID, actorID, "agent-1"))
	if err != nil {
		t.Fatalf("ListTasks(all): %v", err)
	}
	if len(allResp.Msg.GetRelations()) != 2 {
		t.Fatalf("ListTasks(all) relations len=%d, want 2", len(allResp.Msg.GetRelations()))
	}

	// Filtered ListTasks only returns relations touching tasks present in the page.
	filteredResp, err := taskClient.ListTasks(ctx, attachAuth(connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId: wsID.String(),
		ActorId:     actorID.String(),
		SearchQuery: "Task A",
		PageSize:    50,
	}), wsID, actorID, "agent-1"))
	if err != nil {
		t.Fatalf("ListTasks(Task A): %v", err)
	}
	if len(filteredResp.Msg.GetTasks()) != 1 || filteredResp.Msg.GetTasks()[0].GetId() != taskA {
		t.Fatalf("ListTasks(Task A) returned unexpected tasks: %+v", filteredResp.Msg.GetTasks())
	}
	if len(filteredResp.Msg.GetRelations()) != 1 {
		t.Fatalf("ListTasks(Task A) relations len=%d, want 1", len(filteredResp.Msg.GetRelations()))
	}
	rel := filteredResp.Msg.GetRelations()[0]
	if rel.GetSourceTaskId() != taskA || rel.GetTargetTaskId() != taskB {
		t.Fatalf("unexpected relation on filtered ListTasks: %+v", rel)
	}
}
