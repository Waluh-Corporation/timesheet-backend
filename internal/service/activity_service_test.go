package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"timesheet-backend/dto/request"
	"timesheet-backend/internal/domain"
	"timesheet-backend/internal/repository"
	"timesheet-backend/models"
)

type mockActivityRepo struct {
	activities  map[uint]*models.DailyActivity
	projects    map[uint]*models.Project
	users       map[uint]*models.User
	validStatus map[string]bool
	createErr   error
	updateErr   error
	listErr     error
}

func newMockActivityRepo() *mockActivityRepo {
	return &mockActivityRepo{
		activities: make(map[uint]*models.DailyActivity),
		projects:   make(map[uint]*models.Project),
		users:      make(map[uint]*models.User),
		validStatus: map[string]bool{
			"P":  true,
			"BT": true,
			"S":  true,
			"PM": true,
			"V":  true,
			"X":  true,
		},
	}
}

func (m *mockActivityRepo) FindActiveByID(ctx context.Context, id uint) (*models.DailyActivity, error) {
	act, ok := m.activities[id]
	if !ok || !act.IsActive {
		return nil, domain.ErrNotFound
	}
	return act, nil
}

func (m *mockActivityRepo) FindActiveByUserAndDate(ctx context.Context, userID uint, date time.Time) (*models.DailyActivity, error) {
	for _, act := range m.activities {
		if act.UserID == userID && act.Date.Equal(date) && act.IsActive {
			return act, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (m *mockActivityRepo) FindPreviousActiveByUserAndDate(ctx context.Context, userID uint, date time.Time) (*models.DailyActivity, error) {
	var latest *models.DailyActivity
	for _, act := range m.activities {
		if act.UserID == userID && act.IsActive && act.Date.Before(date) {
			if latest == nil || act.Date.After(latest.Date) {
				latest = act
			}
		}
	}
	if latest == nil {
		return nil, domain.ErrNotFound
	}
	return latest, nil
}

func (m *mockActivityRepo) Create(ctx context.Context, activity *models.DailyActivity) error {
	if m.createErr != nil {
		return m.createErr
	}
	activity.ID = uint(len(m.activities) + 1)
	m.activities[activity.ID] = activity
	return nil
}

func (m *mockActivityRepo) Update(ctx context.Context, activity *models.DailyActivity) error {
	if m.updateErr != nil {
		return m.updateErr
	}
	m.activities[activity.ID] = activity
	return nil
}

func (m *mockActivityRepo) ListActiveByUser(ctx context.Context, userID uint, filter repository.ActivityFilter) ([]models.DailyActivity, int64, error) {
	if m.listErr != nil {
		return nil, 0, m.listErr
	}
	var res []models.DailyActivity
	for _, act := range m.activities {
		if act.UserID == userID && act.IsActive {
			res = append(res, *act)
		}
	}
	sort.Slice(res, func(i, j int) bool {
		return res[i].ID < res[j].ID
	})
	return res, int64(len(res)), nil
}

func (m *mockActivityRepo) GetLatestActivityUpdateTime(ctx context.Context, userID uint, month, year int) (time.Time, error) {
	var latest time.Time
	for _, act := range m.activities {
		if act.UserID == userID && int(act.Date.Month()) == month && act.Date.Year() == year && act.IsActive {
			if act.UpdatedAt.After(latest) {
				latest = act.UpdatedAt
			}
		}
	}
	return latest, nil
}

func (m *mockActivityRepo) ValidateStatus(ctx context.Context, status string) (bool, error) {
	return m.validStatus[status], nil
}

func (m *mockActivityRepo) FindActiveProjectByRefID(ctx context.Context, refID uint) (*models.Project, error) {
	proj, ok := m.projects[refID]
	if !ok || !proj.IsActive {
		return nil, errors.New("project not found")
	}
	return proj, nil
}

func (m *mockActivityRepo) FindActiveProjectByCodeOrName(ctx context.Context, projectID, projectName string) (*models.Project, error) {
	for _, p := range m.projects {
		if !p.IsActive {
			continue
		}
		if projectID != "" && projectName != "" {
			if p.Code == projectID && strings.EqualFold(p.Name, projectName) {
				return p, nil
			}
		} else if projectID != "" && p.Code == projectID {
			return p, nil
		} else if projectName != "" && strings.EqualFold(p.Name, projectName) {
			return p, nil
		}
	}
	return nil, errors.New("project not found")
}

func isMatchingMonthlyWitness(act *models.DailyActivity, userID uint, month, year int) bool {
	return act != nil && act.UserID == userID && act.IsActive && act.IsBeritaAcara && act.WitnessID != nil &&
		int(act.Date.Month()) == month && act.Date.Year() == year
}

func (m *mockActivityRepo) GetMonthlyWitness(ctx context.Context, userID uint, month, year int) (*models.User, error) {
	for _, act := range m.activities {
		if !isMatchingMonthlyWitness(act, userID, month, year) {
			continue
		}
		if act.Witness != nil {
			return act.Witness, nil
		}
		if u, ok := m.users[*act.WitnessID]; ok {
			return u, nil
		}
	}
	return nil, nil
}

func (m *mockActivityRepo) UpdateMonthlyWitness(ctx context.Context, userID uint, month, year int, newWitnessID uint) (int64, error) {
	newWitness := m.users[newWitnessID]
	var count int64
	for _, act := range m.activities {
		if act.UserID == userID && act.IsActive && act.IsBeritaAcara {
			if int(act.Date.Month()) == month && act.Date.Year() == year {
				act.WitnessID = &newWitnessID
				act.Witness = newWitness
				count++
			}
		}
	}
	return count, nil
}

func (m *mockActivityRepo) GetEligibleWitnesses(ctx context.Context, excludeUserID uint) ([]models.User, error) {
	var list []models.User
	for _, u := range m.users {
		if u.ID != excludeUserID && u.IsActive && u.Role == models.RoleUser {
			list = append(list, *u)
		}
	}
	return list, nil
}

func (m *mockActivityRepo) FindWitnessByID(ctx context.Context, witnessID uint) (*models.User, error) {
	u, ok := m.users[witnessID]
	if !ok || !u.IsActive {
		return nil, domain.ErrNotFound
	}
	return u, nil
}

func TestActivityService_UpsertDailyActivity(t *testing.T) {
	repo := newMockActivityRepo()
	svc := NewActivityService(repo)
	ctx := context.Background()

	// 1. Invalid date format
	badDateReq := &request.DailyActivityRequest{
		Date:     "invalid-date",
		Activity: "Coding",
	}
	if err := svc.UpsertDailyActivity(ctx, 1, badDateReq); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on bad date, got: %v", err)
	}

	// 2. Invalid status code
	badStatusReq := &request.DailyActivityRequest{
		Date:     "2026-09-20",
		Status:   "INVALID_STATUS",
		Activity: "Coding",
	}
	if err := svc.UpsertDailyActivity(ctx, 1, badStatusReq); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on bad status, got: %v", err)
	}

	// 3. Project resolution by Ref ID failing
	badProjRef := uint(999)
	badProjReq := &request.DailyActivityRequest{
		Date:         "2026-09-20",
		Status:       "P",
		ProjectRefID: &badProjRef,
		Activity:     "Coding",
	}
	if err := svc.UpsertDailyActivity(ctx, 1, badProjReq); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on invalid project ref, got: %v", err)
	}

	// 4. Success Insert (creates new active entry)
	validProjRef := uint(10)
	repo.projects[validProjRef] = &models.Project{
		ID:       validProjRef,
		Code:     "PRJ-01",
		Name:     "Project Alpha",
		IsActive: true,
	}

	validReq := &request.DailyActivityRequest{
		Date:         "2026-09-20",
		StartTime:    "08:30",
		EndTime:      "17:30",
		ProjectRefID: &validProjRef,
		Activity:     "First implementation",
	}
	if err := svc.UpsertDailyActivity(ctx, 1, validReq); err != nil {
		t.Fatalf("unexpected error on upsert: %v", err)
	}

	if len(repo.activities) != 1 {
		t.Fatalf("expected 1 activity created, got %d", len(repo.activities))
	}
	act := repo.activities[1]
	if act.Status != "P" {
		t.Errorf("expected default status P, got %s", act.Status)
	}
	if act.GetProjectCode() != "PRJ-01" || act.GetProjectName() != "Project Alpha" {
		t.Errorf("project fields mismatch: code=%s, name=%s", act.GetProjectCode(), act.GetProjectName())
	}

	// 5. Success Update (same date, same user -> update existing)
	updateReq := &request.DailyActivityRequest{
		Date:         "2026-09-20",
		StartTime:    "09:00",
		EndTime:      "18:00",
		Status:       "BT",
		ProjectRefID: &validProjRef,
		Activity:     "Updated implementation",
	}
	if err := svc.UpsertDailyActivity(ctx, 1, updateReq); err != nil {
		t.Fatalf("unexpected error on update: %v", err)
	}

	if len(repo.activities) != 1 {
		t.Fatalf("expected still 1 activity after update, got %d", len(repo.activities))
	}
	updated := repo.activities[1]
	if updated.Status != "BT" || updated.StartTime != "09:00" || updated.Activity != "Updated implementation" {
		t.Errorf("activity not properly updated: %+v", updated)
	}
}

func TestActivityService_GetDailyActivity(t *testing.T) {
	repo := newMockActivityRepo()
	svc := NewActivityService(repo)
	ctx := context.Background()

	parsedDate, _ := time.Parse("2006-01-02", "2026-09-20")
	proj55 := &models.Project{ID: 55, Code: "PRJ-55", Name: "Project Beta", AppImpacted: "Beta App", IsActive: true}
	repo.projects[55] = proj55
	projRefID := uint(55)
	repo.activities[1] = &models.DailyActivity{
		ID:           1,
		UserID:       100,
		Date:         parsedDate,
		StartTime:    "08:30",
		EndTime:      "17:30",
		Status:       "P",
		Activity:     "Test task",
		ProjectRefID: &projRefID,
		ProjectRef:   proj55,
		IsActive:     true,
	}

	// 1. Not found
	_, err := svc.GetDailyActivity(ctx, 100, 999)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got: %v", err)
	}

	// 2. Forbidden (other user)
	_, err = svc.GetDailyActivity(ctx, 999, 1)
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got: %v", err)
	}

	// 3. Success
	resp, err := svc.GetDailyActivity(ctx, 100, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.ID != 1 || resp.Activity != "Test task" {
		t.Errorf("unexpected response: %+v", resp)
	}
	if resp.AppImpacted != "Beta App" {
		t.Errorf("expected AppImpacted 'Beta App', got %q", resp.AppImpacted)
	}
	if resp.ProjectRefID == nil || *resp.ProjectRefID != 55 {
		t.Errorf("expected ProjectRefID 55, got %v", resp.ProjectRefID)
	}
	if resp.ProjectRef == nil || resp.ProjectRef.Name != "Project Beta" {
		t.Errorf("expected ProjectRef to be populated, got %+v", resp.ProjectRef)
	}
}

func TestActivityService_ListActivities(t *testing.T) { // NOSONAR
	repo := newMockActivityRepo()
	svc := NewActivityService(repo)
	ctx := context.Background()

	parsedDate, _ := time.Parse("2006-01-02", "2026-09-20")
	proj55 := &models.Project{ID: 55, Code: "PRJ-55", Name: "Project Beta", AppImpacted: "Beta App", IsActive: true}
	projRefID := uint(55)
	repo.activities[1] = &models.DailyActivity{
		ID:           1,
		UserID:       100,
		Date:         parsedDate,
		StartTime:    "08:30",
		EndTime:      "17:30",
		Status:       "P",
		Activity:     "Task 1",
		ProjectRefID: &projRefID,
		ProjectRef:   proj55,
		IsActive:     true,
	}
	repo.activities[2] = &models.DailyActivity{
		ID:        2,
		UserID:    100,
		Date:      parsedDate.AddDate(0, 0, 1),
		StartTime: "08:30",
		EndTime:   "17:30",
		Status:    "P",
		Activity:  "Task 2",
		IsActive:  true,
	}

	filter := repository.ActivityFilter{
		Page:  1,
		Limit: 10,
	}

	list, meta, err := svc.ListActivities(ctx, 100, filter)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 activities, got %d", len(list))
	}
	if meta.TotalRows != 2 || meta.TotalPages != 1 || meta.Page != 1 {
		t.Errorf("pagination meta mismatch: %+v", meta)
	}
	if list[0].AppImpacted != "Beta App" {
		t.Errorf("expected list[0].AppImpacted 'Beta App', got %q", list[0].AppImpacted)
	}
	if list[0].ProjectRefID == nil || *list[0].ProjectRefID != 55 {
		t.Errorf("expected list[0].ProjectRefID 55, got %v", list[0].ProjectRefID)
	}

	// 2. IsAll = true with totalRows > 0
	listAll, metaAll, err := svc.ListActivities(ctx, 100, repository.ActivityFilter{IsAll: true})
	if err != nil || len(listAll) != 2 || metaAll.Limit != 2 {
		t.Fatalf("expected IsAll to set limit to 2, got: %+v", metaAll)
	}

	// 3. IsAll = true with 0 rows
	listEmpty, metaEmpty, err := svc.ListActivities(ctx, 9999, repository.ActivityFilter{IsAll: true})
	if err != nil || len(listEmpty) != 0 || metaEmpty.Limit != 1 {
		t.Fatalf("expected IsAll with 0 rows to set limit to 1, got: %+v", metaEmpty)
	}

	// 4. Limit <= 0 and Page < 1
	_, metaDefault, err := svc.ListActivities(ctx, 100, repository.ActivityFilter{Page: 0, Limit: -1})
	if err != nil || metaDefault.Page != 1 || metaDefault.Limit != 10 {
		t.Fatalf("expected default page=1 and limit=10, got: %+v", metaDefault)
	}

	// 5. Limit > 100
	_, metaCap, err := svc.ListActivities(ctx, 100, repository.ActivityFilter{Page: 1, Limit: 200})
	if err != nil || metaCap.Limit != 100 {
		t.Fatalf("expected capped limit=100, got: %+v", metaCap)
	}

	// 6. Repo list error
	repo.listErr = errors.New("db query failed")
	_, _, err = svc.ListActivities(ctx, 100, filter)
	if err == nil {
		t.Fatal("expected error on repo.ListActiveByUser failure, got nil")
	}
}

func TestActivityService_UpsertProjectResolution(t *testing.T) {
	repo := newMockActivityRepo()
	svc := NewActivityService(repo)
	ctx := context.Background()

	proj := &models.Project{
		ID:          55,
		Code:        "PRJ-55",
		Name:        "Project Beta",
		AppImpacted: "Beta App",
		IsActive:    true,
	}
	repo.projects[proj.ID] = proj

	// Resolve by ProjectRefID
	projID := uint(55)
	req := &request.DailyActivityRequest{
		Date:         "2026-09-21",
		StartTime:    "08:00",
		EndTime:      "17:00",
		ProjectRefID: &projID,
		Activity:     "Beta development",
	}
	if err := svc.UpsertDailyActivity(ctx, 10, req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	saved := repo.activities[1]
	if saved.ProjectRefID == nil || *saved.ProjectRefID != 55 {
		t.Errorf("expected ProjectRefID 55, got: %v", saved.ProjectRefID)
	}
	if saved.GetProjectCode() != "PRJ-55" || saved.GetProjectName() != "Project Beta" {
		t.Errorf("expected project code/name from ref, got %s / %s", saved.GetProjectCode(), saved.GetProjectName())
	}

	// Empty project
	reqEmptyProj := &request.DailyActivityRequest{
		Date:      "2026-09-22",
		StartTime: "08:00",
		EndTime:   "17:00",
		Activity:  "No project activity",
	}
	if err := svc.UpsertDailyActivity(ctx, 10, reqEmptyProj); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	savedEmpty := repo.activities[2]
	if savedEmpty.ProjectRefID != nil {
		t.Errorf("expected nil ProjectRefID, got: %v", savedEmpty.ProjectRefID)
	}
	if savedEmpty.GetProjectCode() != "" || savedEmpty.GetProjectName() != "" {
		t.Errorf("expected empty project code/name, got %s / %s", savedEmpty.GetProjectCode(), savedEmpty.GetProjectName())
	}

	// Project resolved by Code and Name fallback when ProjectRefID is nil
	reqCodeName := &request.DailyActivityRequest{
		Date:        "2026-09-23",
		StartTime:   "08:00",
		EndTime:     "17:00",
		ProjectID:   "PRJ-55",
		ProjectName: "Project Beta",
		Activity:    "Fallback resolution",
	}
	if err := svc.UpsertDailyActivity(ctx, 10, reqCodeName); err != nil {
		t.Fatalf("unexpected error on fallback resolution: %v", err)
	}
	savedFallback := repo.activities[3]
	if savedFallback.ProjectRefID == nil || *savedFallback.ProjectRefID != 55 {
		t.Errorf("expected ProjectRefID 55 from fallback, got: %v", savedFallback.ProjectRefID)
	}
	if savedFallback.GetAppImpacted() != "Beta App" {
		t.Errorf("expected AppImpacted 'Beta App' from fallback, got %q", savedFallback.GetAppImpacted())
	}
}

func TestActivityService_WorkingHoursValidation(t *testing.T) { // NOSONAR
	repo := newMockActivityRepo()
	svc := NewActivityService(repo)
	ctx := context.Background()

	tests := []struct {
		name        string
		startTime   string
		endTime     string
		expectError bool
		errContains string
	}{
		{
			name:        "valid normal hours",
			startTime:   "08:00",
			endTime:     "17:00",
			expectError: false,
		},
		{
			name:        "empty hours allowed",
			startTime:   "",
			endTime:     "",
			expectError: false,
		},
		{
			name:        "check-out earlier than check-in (06:00 < 07:00)",
			startTime:   "07:00",
			endTime:     "06:00",
			expectError: true,
			errContains: "Check-out time (06:00) must be later than check-in time (07:00)",
		},
		{
			name:        "check-in equals check-out (08:00 == 08:00)",
			startTime:   "08:00",
			endTime:     "08:00",
			expectError: true,
			errContains: "Check-out time (08:00) must be later than check-in time (08:00)",
		},
		{
			name:        "invalid check-in format",
			startTime:   "25:00",
			endTime:     "17:00",
			expectError: true,
			errContains: "Invalid check-in time format",
		},
		{
			name:        "invalid check-out format",
			startTime:   "08:00",
			endTime:     "99:99",
			expectError: true,
			errContains: "Invalid check-out time format",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := &request.DailyActivityRequest{
				Date:      "2026-09-20",
				StartTime: tc.startTime,
				EndTime:   tc.endTime,
				Status:    "P",
				Activity:  "Test task",
			}
			err := svc.UpsertDailyActivity(ctx, 1, req)
			if tc.expectError {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !errors.Is(err, domain.ErrInvalidInput) {
					t.Errorf("expected ErrInvalidInput, got %v", err)
				}
				if !strings.Contains(err.Error(), tc.errContains) {
					t.Errorf("expected error message to contain %q, got: %s", tc.errContains, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestActivityService_UpsertDailyActivity_PeriodLimits(t *testing.T) { // NOSONAR
	repo := newMockActivityRepo()
	svc := NewActivityService(repo)
	// Pin service time to October 15, 2026
	refTime := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	if actImpl, ok := svc.(interface{ SetNowFunc(func() time.Time) }); ok {
		actImpl.SetNowFunc(func() time.Time { return refTime })
	}

	tests := []struct {
		name        string
		date        string
		isAdmin     bool
		expectError bool
		errContains string
	}{
		{
			name:        "current month date is allowed",
			date:        "2026-10-10",
			isAdmin:     false,
			expectError: false,
		},
		{
			name:        "previous month (1 month ago) is allowed",
			date:        "2026-09-15",
			isAdmin:     false,
			expectError: false,
		},
		{
			name:        "first day of previous month is allowed",
			date:        "2026-09-01",
			isAdmin:     false,
			expectError: false,
		},
		{
			name:        "two months ago is rejected for regular user",
			date:        "2026-08-31",
			isAdmin:     false,
			expectError: true,
			errContains: "timesheet date cannot be older than the previous month (maximum 1 month)",
		},
		{
			name:        "future month is rejected for regular user",
			date:        "2026-11-01",
			isAdmin:     false,
			expectError: true,
			errContains: "timesheet date cannot be in future months",
		},
		{
			name:        "two months ago is allowed for admin",
			date:        "2026-08-15",
			isAdmin:     true,
			expectError: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.isAdmin {
				ctx = domain.WithUserRole(ctx, "admin")
			}
			req := &request.DailyActivityRequest{
				Date:      tc.date,
				StartTime: "08:00",
				EndTime:   "17:00",
				Status:    "P",
				Activity:  "Test task",
			}
			err := svc.UpsertDailyActivity(ctx, 1, req)
			if tc.expectError {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !errors.Is(err, domain.ErrInvalidInput) {
					t.Errorf("expected ErrInvalidInput, got %v", err)
				}
				if !strings.Contains(err.Error(), tc.errContains) {
					t.Errorf("expected error containing %q, got: %s", tc.errContains, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestActivityService_GetPreviousDailyActivity(t *testing.T) { // NOSONAR
	loc, _ := time.LoadLocation("Asia/Jakarta")
	friDate := time.Date(2026, 10, 9, 0, 0, 0, 0, loc)  // Friday
	monDate := time.Date(2026, 10, 12, 0, 0, 0, 0, loc) // Monday

	proj := &models.Project{
		ID:          10,
		Code:        "PRJ-PREV",
		Name:        "Previous Project",
		AppImpacted: "Mobile App",
		IsActive:    true,
	}

	tests := []struct {
		name         string
		setupRepo    func(*mockActivityRepo)
		targetDate   string
		nowTime      time.Time
		userID       uint
		expectError  bool
		errType      error
		expectedDesc string
		expectedProj string
	}{
		{
			name: "success - finds previous Friday activity when target date is Monday",
			setupRepo: func(r *mockActivityRepo) {
				r.projects[proj.ID] = proj
				r.activities[1] = &models.DailyActivity{
					ID:           1,
					UserID:       1,
					Date:         friDate,
					StartTime:    "08:30",
					EndTime:      "17:30",
					Status:       "P",
					Activity:     "Finished sprint backlog item 42",
					ProjectRefID: &proj.ID,
					ProjectRef:   proj,
					IsActive:     true,
				}
			},
			targetDate:   "2026-10-12",
			userID:       1,
			expectError:  false,
			expectedDesc: "Finished sprint backlog item 42",
			expectedProj: "Previous Project",
		},
		{
			name: "success - defaults to current day when targetDate is empty",
			setupRepo: func(r *mockActivityRepo) {
				r.activities[1] = &models.DailyActivity{
					ID:        1,
					UserID:    1,
					Date:      friDate,
					StartTime: "08:00",
					EndTime:   "17:00",
					Status:    "P",
					Activity:  "Routine Friday maintenance",
					IsActive:  true,
				}
			},
			targetDate:   "",
			nowTime:      monDate,
			userID:       1,
			expectError:  false,
			expectedDesc: "Routine Friday maintenance",
		},
		{
			name: "success - excludes Berita Acara fields (is_berita_acara, witness, notes) when previous activity was a BA",
			setupRepo: func(r *mockActivityRepo) {
				witnessID := uint(2)
				witnessUser := &models.User{ID: 2, Name: "Witness User"}
				r.users[witnessID] = witnessUser
				r.activities[1] = &models.DailyActivity{
					ID:               1,
					UserID:           1,
					Date:             friDate,
					StartTime:        "08:00",
					EndTime:          "17:00",
					Status:           "P",
					Activity:         "Investigating critical production issue",
					IsActive:         true,
					IsBeritaAcara:    true,
					WitnessID:        &witnessID,
					Witness:          witnessUser,
					BeritaAcaraNotes: "Lupa tap out karena evakuasi gedung",
				}
			},
			targetDate:   "2026-10-12",
			userID:       1,
			expectError:  false,
			expectedDesc: "Investigating critical production issue",
		},
		{
			name: "error - not found when user has no prior activities",
			setupRepo: func(r *mockActivityRepo) {
				// No activities seeded for userID 2
			},
			targetDate:  "2026-10-12",
			userID:      2,
			expectError: true,
			errType:     domain.ErrNotFound,
		},
		{
			name: "error - not found when all activities are after target date",
			setupRepo: func(r *mockActivityRepo) {
				r.activities[1] = &models.DailyActivity{
					ID:       1,
					UserID:   1,
					Date:     monDate,
					Activity: "Monday task",
					IsActive: true,
				}
			},
			targetDate:  "2026-10-09", // querying before Monday
			userID:      1,
			expectError: true,
			errType:     domain.ErrNotFound,
		},
		{
			name:        "error - invalid target date format",
			setupRepo:   func(r *mockActivityRepo) {},
			targetDate:  "12-10-2026",
			userID:      1,
			expectError: true,
			errType:     domain.ErrInvalidInput,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockActivityRepo()
			if tc.setupRepo != nil {
				tc.setupRepo(repo)
			}

			svc := NewActivityService(repo)
			if !tc.nowTime.IsZero() {
				if s, ok := svc.(*activityService); ok {
					s.SetNowFunc(func() time.Time {
						return tc.nowTime
					})
				}
			}

			ctx := context.Background()
			res, err := svc.GetPreviousDailyActivity(ctx, tc.userID, tc.targetDate)
			if tc.expectError {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if tc.errType != nil && !errors.Is(err, tc.errType) {
					t.Errorf("expected error type %v, got %v", tc.errType, err)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if res == nil {
					t.Fatal("expected non-nil response")
				}
				if tc.expectedDesc != "" && res.Activity != tc.expectedDesc {
					t.Errorf("expected activity description %q, got %q", tc.expectedDesc, res.Activity)
				}
				if tc.expectedProj != "" && res.ProjectName != tc.expectedProj {
					t.Errorf("expected project name %q, got %q", tc.expectedProj, res.ProjectName)
				}
				if res.StartTime != "" {
					t.Errorf("expected start time to be empty when copying previous activity, got %q", res.StartTime)
				}
				if res.EndTime != "" {
					t.Errorf("expected end time to be empty when copying previous activity, got %q", res.EndTime)
				}
				if res.IsBeritaAcara {
					t.Errorf("expected is_berita_acara to be false when copying previous activity, got true")
				}
				if res.WitnessID != nil {
					t.Errorf("expected witness_id to be nil when copying previous activity, got %v", *res.WitnessID)
				}
				if res.Witness != nil {
					t.Errorf("expected witness to be nil when copying previous activity, got %+v", res.Witness)
				}
				if res.BeritaAcaraNotes != "" {
					t.Errorf("expected berita_acara_notes to be empty when copying previous activity, got %q", res.BeritaAcaraNotes)
				}
			}
		})
	}
}

func setupBeritaAcaraTestService(repo *mockActivityRepo) ActivityService {
	u1 := &models.User{ID: 1, Username: "user1", Name: "Employee One", Role: models.RoleUser, IsActive: true}
	u2 := &models.User{ID: 2, Username: "user2", Name: "Witness A", Role: models.RoleUser, IsActive: true}
	u3 := &models.User{ID: 3, Username: "user3", Name: "Witness B", Role: models.RoleUser, IsActive: true}
	admin := &models.User{ID: 4, Username: "admin", Name: "Admin User", Role: models.RoleAdmin, IsActive: true}
	inactive := &models.User{ID: 5, Username: "inactive", Name: "Inactive User", Role: models.RoleUser, IsActive: false}

	repo.users[1] = u1
	repo.users[2] = u2
	repo.users[3] = u3
	repo.users[4] = admin
	repo.users[5] = inactive

	svc := NewActivityService(repo)
	if s, ok := svc.(*activityService); ok {
		s.SetNowFunc(func() time.Time {
			return time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
		})
	}
	return svc
}

func TestActivityService_BeritaAcara_Validation(t *testing.T) {
	repo := newMockActivityRepo()
	ctx := context.Background()
	svc := setupBeritaAcaraTestService(repo)

	// Case 0: BA entry without BeritaAcaraNotes -> error
	reqNoNotes := &request.DailyActivityRequest{
		Date:          "2026-11-02",
		Status:        "BT",
		Activity:      "BA task without notes",
		IsBeritaAcara: true,
	}
	err := svc.UpsertDailyActivity(ctx, 1, reqNoNotes)
	if err == nil {
		t.Fatal("expected error on BA entry without notes, got nil")
	}
	var userErr *domain.UserError
	if !errors.As(err, &userErr) || !strings.Contains(userErr.Msg, "Berita acara notes are required") {
		t.Fatalf("expected 'Berita acara notes are required', got: %v", err)
	}

	// Case 1: First BA entry in month without witness_id -> error
	reqNoWitness := &request.DailyActivityRequest{
		Date:             "2026-11-02",
		Status:           "BT",
		Activity:         "BA task without witness",
		IsBeritaAcara:    true,
		BeritaAcaraNotes: "Ada kendala jaringan",
	}
	err = svc.UpsertDailyActivity(ctx, 1, reqNoWitness)
	if err == nil {
		t.Fatal("expected error on first BA entry without witness_id, got nil")
	}
	if !errors.As(err, &userErr) || !strings.Contains(userErr.Msg, "Berita acara witness is required") {
		t.Fatalf("expected 'Berita acara witness is required' message, got: %v", err)
	}

	// Case 2: Self as witness -> error
	selfID := uint(1)
	reqSelfWitness := &request.DailyActivityRequest{
		Date:             "2026-11-02",
		Status:           "BT",
		Activity:         "BA task with self as witness",
		IsBeritaAcara:    true,
		WitnessID:        &selfID,
		BeritaAcaraNotes: "Ada kendala jaringan",
	}
	err = svc.UpsertDailyActivity(ctx, 1, reqSelfWitness)
	if err == nil {
		t.Fatal("expected error on self witness, got nil")
	}
	if !errors.As(err, &userErr) || !strings.Contains(userErr.Msg, "Cannot select yourself as a berita acara witness") {
		t.Fatalf("expected self-witness error, got: %v", err)
	}

	// Case 3: Admin as witness -> error
	adminID := uint(4)
	reqAdminWitness := &request.DailyActivityRequest{
		Date:             "2026-11-02",
		Status:           "BT",
		Activity:         "BA task with admin witness",
		IsBeritaAcara:    true,
		WitnessID:        &adminID,
		BeritaAcaraNotes: "Ada kendala jaringan",
	}
	err = svc.UpsertDailyActivity(ctx, 1, reqAdminWitness)
	if err == nil {
		t.Fatal("expected error on admin witness, got nil")
	}
	if !errors.As(err, &userErr) || !strings.Contains(userErr.Msg, "Witness must be a user with 'user' role") {
		t.Fatalf("expected admin-witness error, got: %v", err)
	}

	// Case 4: Inactive user as witness -> error
	inactiveID := uint(5)
	reqInactiveWitness := &request.DailyActivityRequest{
		Date:             "2026-11-02",
		Status:           "BT",
		Activity:         "BA task with inactive witness",
		IsBeritaAcara:    true,
		WitnessID:        &inactiveID,
		BeritaAcaraNotes: "Ada kendala jaringan",
	}
	err = svc.UpsertDailyActivity(ctx, 1, reqInactiveWitness)
	if err == nil {
		t.Fatal("expected error on inactive witness, got nil")
	}
}

func TestActivityService_BeritaAcara_LockingAndAutoFill(t *testing.T) {
	repo := newMockActivityRepo()
	ctx := context.Background()
	svc := setupBeritaAcaraTestService(repo)

	// Case 5: Valid first BA entry with User 2 (Witness A) -> success
	w2ID := uint(2)
	reqValid := &request.DailyActivityRequest{
		Date:             "2026-11-02",
		Status:           "BT",
		Activity:         "BA task day 1",
		IsBeritaAcara:    true,
		WitnessID:        &w2ID,
		BeritaAcaraNotes: "First note",
	}
	if err := svc.UpsertDailyActivity(ctx, 1, reqValid); err != nil {
		t.Fatalf("unexpected error on valid BA entry: %v", err)
	}

	// Case 6: Second BA entry in same month without witness_id -> auto-fills User 2
	reqAutoFill := &request.DailyActivityRequest{
		Date:             "2026-11-03",
		Status:           "BT",
		Activity:         "BA task day 2 auto fill",
		IsBeritaAcara:    true,
		BeritaAcaraNotes: "Second note",
	}
	if err := svc.UpsertDailyActivity(ctx, 1, reqAutoFill); err != nil {
		t.Fatalf("unexpected error on auto-fill BA entry: %v", err)
	}
	d2, _ := time.ParseInLocation(dateFormatYYYYMMDD, "2026-11-03", jakartaLocation())
	act2, err := repo.FindActiveByUserAndDate(ctx, 1, d2)
	if err != nil || act2.WitnessID == nil || *act2.WitnessID != 2 {
		t.Fatalf("expected WitnessID auto-filled to 2, got: %v", act2)
	}

	// Case 7: Second BA entry in same month with DIFFERENT witness (User 3) -> rejected
	w3ID := uint(3)
	reqDifferentWitness := &request.DailyActivityRequest{
		Date:             "2026-11-04",
		Status:           "BT",
		Activity:         "BA task day 3 different witness",
		IsBeritaAcara:    true,
		WitnessID:        &w3ID,
		BeritaAcaraNotes: "Third note",
	}
	err = svc.UpsertDailyActivity(ctx, 1, reqDifferentWitness)
	if err == nil {
		t.Fatal("expected error on different witness in same month, got nil")
	}
	var userErr *domain.UserError
	if !errors.As(err, &userErr) || !strings.Contains(userErr.Msg, "The witness for this month has already been designated as") {
		t.Fatalf("expected locked witness error, got: %v", err)
	}

	// Check Monthly Witness API
	mw, err := svc.GetMonthlyWitness(ctx, 1, 11, 2026)
	if err != nil || mw == nil {
		t.Fatalf("expected monthly witness, got: %v, err: %v", mw, err)
	}
	if mw.ID != 2 || mw.Name != "Witness A" {
		t.Errorf("expected witness A (id 2), got: %+v", mw)
	}

	// Case 8: Update Monthly Witness to User 3 (Witness B) -> succeeds
	rows, updatedWitness, err := svc.UpdateMonthlyWitness(ctx, 1, 11, 2026, 3)
	if err != nil {
		t.Fatalf("unexpected error on UpdateMonthlyWitness: %v", err)
	}
	if rows != 2 {
		t.Errorf("expected 2 rows updated, got: %d", rows)
	}
	if updatedWitness.ID != 3 || updatedWitness.Name != "Witness B" {
		t.Errorf("expected updated witness to be Witness B (id 3), got: %+v", updatedWitness)
	}

	d1, _ := time.ParseInLocation(dateFormatYYYYMMDD, "2026-11-02", jakartaLocation())
	act1, _ := repo.FindActiveByUserAndDate(ctx, 1, d1)
	if act1.WitnessID == nil || *act1.WitnessID != 3 {
		t.Errorf("expected act1 witness updated to 3, got: %v", act1.WitnessID)
	}
}

func TestActivityService_GetEligibleWitnesses(t *testing.T) {
	repo := newMockActivityRepo()
	ctx := context.Background()

	repo.users[1] = &models.User{ID: 1, Username: "user1", Role: models.RoleUser, IsActive: true}
	repo.users[2] = &models.User{ID: 2, Username: "user2", Role: models.RoleUser, IsActive: true}
	repo.users[3] = &models.User{ID: 3, Username: "user3", Role: models.RoleUser, IsActive: true}
	repo.users[4] = &models.User{ID: 4, Username: "admin", Role: models.RoleAdmin, IsActive: true}
	repo.users[5] = &models.User{ID: 5, Username: "inactive", Role: models.RoleUser, IsActive: false}

	svc := NewActivityService(repo)
	witnesses, err := svc.GetEligibleWitnesses(ctx, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Should only include active RoleUser excluding user 1: users 2 and 3
	if len(witnesses) != 2 {
		t.Fatalf("expected 2 witnesses, got %d", len(witnesses))
	}
	for _, w := range witnesses {
		if w.ID == 1 || w.ID == 4 || w.ID == 5 {
			t.Errorf("unexpected witness in list: %d", w.ID)
		}
	}
}

type mockLockedBASubRepo struct {
	repository.SubmissionRepository
	baLocked bool
}

func (m *mockLockedBASubRepo) IsTimesheetLocked(ctx context.Context, userID uint, month, year int) (bool, error) {
	return false, nil
}

func (m *mockLockedBASubRepo) IsBeritaAcaraLocked(ctx context.Context, userID uint, month, year int) (bool, error) {
	return m.baLocked, nil
}

func TestActivityService_CannotUncheckBeritaAcaraWhenLocked(t *testing.T) {
	repo := newMockActivityRepo()
	ctx := context.Background()

	now := time.Now().In(jakartaLocation())
	targetDate := time.Date(now.Year(), now.Month(), 5, 0, 0, 0, 0, jakartaLocation())
	dateStr := targetDate.Format(dateFormatYYYYMMDD)

	wID := uint(2)
	repo.activities[1] = &models.DailyActivity{
		ID:               1,
		UserID:           1,
		Date:             targetDate,
		StartTime:        "08:00",
		EndTime:          "17:00",
		Status:           "P",
		Activity:         "Incident work",
		IsBeritaAcara:    true,
		WitnessID:        &wID,
		BeritaAcaraNotes: "Forgot clock in",
		IsActive:         true,
	}

	subRepo := &mockLockedBASubRepo{baLocked: true}
	svc := NewActivityService(repo, subRepo)

	err := svc.UpsertDailyActivity(ctx, 1, &request.DailyActivityRequest{
		Date:          dateStr,
		StartTime:     "08:00",
		EndTime:       "17:00",
		Status:        "P",
		Activity:      "Tried to uncheck BA",
		IsBeritaAcara: false,
	})
	if err == nil {
		t.Fatal("expected ErrLockedPeriod when unchecking IsBeritaAcara on locked period, got nil")
	}
	var userErr *domain.UserError
	if !errors.As(err, &userErr) || !errors.Is(userErr.Err, domain.ErrLockedPeriod) {
		t.Fatalf("expected ErrLockedPeriod, got: %v", err)
	}
}
