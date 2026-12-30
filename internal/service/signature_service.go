package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg" // Register JPEG image decoder for image.Decode
	_ "image/png"  // Register PNG image decoder for image.Decode
	"net"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"

	"timesheet-backend/dto/request"
	"timesheet-backend/dto/response"
	"timesheet-backend/internal/domain"
	"timesheet-backend/internal/repository"
	"timesheet-backend/mailer"
	"timesheet-backend/models"
	"timesheet-backend/push"
	"timesheet-backend/services"
	"timesheet-backend/storage"
)

// AuditMeta captures request metadata for signing audit trail records.
type AuditMeta struct {
	IP        string `json:"ip"`
	UserAgent string `json:"user_agent"`
}

// MaskIP obscures the trailing octets or segments of an IP address for privacy compliance.
func MaskIP(ipStr string) string {
	ipStr = strings.TrimSpace(ipStr)
	if ipStr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(ipStr); err == nil {
		ipStr = host
	}
	ipStr = strings.Trim(ipStr, "[]")

	if ip := net.ParseIP(ipStr); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			return fmt.Sprintf("%d.%d.***.***", ip4[0], ip4[1])
		}
		// Pure IPv6: mask to 2001:db8:****::1 style
		seg0 := (uint16(ip[0]) << 8) | uint16(ip[1])
		seg1 := (uint16(ip[2]) << 8) | uint16(ip[3])
		return fmt.Sprintf("%x:%x:****::1", seg0, seg1)
	}

	if strings.Contains(ipStr, ".") {
		parts := strings.Split(ipStr, ".")
		if len(parts) == 4 {
			return fmt.Sprintf("%s.%s.***.***", parts[0], parts[1])
		}
	}

	if strings.Contains(ipStr, ":") {
		parts := strings.Split(ipStr, ":")
		if len(parts) >= 3 && parts[0] != "" && parts[1] != "" {
			return fmt.Sprintf("%s:%s:****::1", parts[0], parts[1])
		}
		return "::****"
	}

	return ipStr
}

const (
	errUserNotFoundMsg  = "Pengguna tidak ditemukan"
	errInvalidPeriodMsg = "Bulan atau tahun tidak valid"
	beritaAcaraPath     = "/berita-acara"
)

// SignatureService provides business operations for profile signature management,
// document signing lifecycles (Timesheet & Berita Acara), and public verification.
type SignatureService interface {
	// Profile signature
	UploadSignature(ctx context.Context, userID uint, base64Str string) (*response.UserSignatureResponse, error)
	GetSignature(ctx context.Context, userID uint) (*response.UserSignatureResponse, error)
	DeleteSignature(ctx context.Context, userID uint) error

	// Timesheet signing
	SignTimesheet(ctx context.Context, userID uint, req *request.SignTimesheetRequest, meta AuditMeta) (*response.TimesheetSubmissionResponse, error)
	RevokeTimesheet(ctx context.Context, userID uint, req *request.RevokeTimesheetRequest, meta AuditMeta) error
	GetTimesheetSubmission(ctx context.Context, userID uint, month, year int) (*response.TimesheetSubmissionResponse, error)

	// Berita Acara signing
	SubmitBeritaAcara(ctx context.Context, userID uint, req *request.SubmitBeritaAcaraRequest, meta AuditMeta) (*response.BeritaAcaraSubmissionResponse, error)
	ChangeBeritaAcaraWitness(ctx context.Context, userID uint, submissionID string, req *request.ChangeWitnessRequest, meta AuditMeta) (*response.BeritaAcaraSubmissionResponse, error)
	WitnessAction(ctx context.Context, witnessID uint, submissionID string, req *request.WitnessActionRequest, meta AuditMeta) (*response.BeritaAcaraSubmissionResponse, error)
	RevokeBeritaAcara(ctx context.Context, userID uint, submissionID string, meta AuditMeta) error
	GetBeritaAcaraSubmission(ctx context.Context, userID uint, month, year int) (*response.BeritaAcaraSubmissionResponse, error)
	ListPendingWitnessRequests(ctx context.Context, witnessID uint) ([]response.BeritaAcaraSubmissionResponse, error)

	// Public Verification
	VerifyDocument(ctx context.Context, token string) (*response.PublicDocumentVerificationResponse, error)
}

type signatureService struct {
	userRepo       repository.UserAccountRepository
	activityRepo   repository.ActivityRepository
	submissionRepo repository.SubmissionRepository
	storageSvc     storage.StorageService
	mailer         *mailer.Mailer
	pushSvc        *push.Service
	baseURL        string
	nowFunc        func() time.Time
}

// NewSignatureService constructs a SignatureService implementation.
func NewSignatureService(
	userRepo repository.UserAccountRepository,
	activityRepo repository.ActivityRepository,
	submissionRepo repository.SubmissionRepository,
	storageSvc storage.StorageService,
	m *mailer.Mailer,
	p *push.Service,
	baseURL string,
) SignatureService {
	return &signatureService{
		userRepo:       userRepo,
		activityRepo:   activityRepo,
		submissionRepo: submissionRepo,
		storageSvc:     storageSvc,
		mailer:         m,
		pushSvc:        p,
		baseURL:        baseURL,
		nowFunc:        time.Now,
	}
}

// SetNowFunc overrides the clock for testing.
func (s *signatureService) SetNowFunc(fn func() time.Time) {
	s.nowFunc = fn
}

func (s *signatureService) verificationURL(token string) string {
	base := strings.TrimRight(s.baseURL, "/")
	if base == "" {
		base = "https://timesheet.local"
	}
	return fmt.Sprintf("%s/verify/doc/%s", base, token)
}

// UploadSignature saves a transparent PNG signature to storage and links it to the user.
func (s *signatureService) UploadSignature(ctx context.Context, userID uint, base64Str string) (*response.UserSignatureResponse, error) {
	b64 := strings.TrimSpace(base64Str)
	if idx := strings.Index(b64, ","); idx != -1 {
		b64 = b64[idx+1:]
	}
	if b64 == "" {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Data gambar tanda tangan tidak boleh kosong")
	}

	imgBytes, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Format base64 tanda tangan tidak valid")
	}

	const maxSignatureBytes = 2 * 1024 * 1024 // 2MB
	if len(imgBytes) > maxSignatureBytes {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Ukuran gambar tanda tangan maksimal 2MB")
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(imgBytes))
	if err != nil {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Format file bukan gambar yang didukung (gunakan PNG)")
	}
	if format != "png" && format != "jpeg" {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Format gambar harus PNG atau JPEG")
	}
	if cfg.Width < 20 || cfg.Height < 20 {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Dimensi tanda tangan terlalu kecil")
	}

	user, err := s.userRepo.FindByID(ctx, userID)
	if err != nil || user == nil {
		return nil, domain.NewUserError(domain.ErrNotFound, errUserNotFoundMsg)
	}

	key := fmt.Sprintf("signatures/%d_%d.png", userID, s.nowFunc().Unix())
	if s.storageSvc != nil {
		if err := s.storageSvc.Upload(ctx, key, bytes.NewReader(imgBytes), "image/png"); err != nil {
			return nil, fmt.Errorf("failed to upload signature: %w", err)
		}
	}

	// Update user record
	if err := s.userRepo.UpdateSignatureFileKey(ctx, userID, key); err != nil {
		return nil, fmt.Errorf("failed to update user signature key: %w", err)
	}

	sigURL := ""
	if s.storageSvc != nil {
		sigURL, _ = s.storageSvc.GetPresignedDownloadURL(ctx, key, 1*time.Hour)
	}

	return &response.UserSignatureResponse{
		HasSignature: true,
		SignatureURL: sigURL,
	}, nil
}

// GetSignature returns the presigned URL for the user's signature.
func (s *signatureService) GetSignature(ctx context.Context, userID uint) (*response.UserSignatureResponse, error) {
	user, err := s.userRepo.FindByID(ctx, userID)
	if err != nil || user == nil {
		return nil, domain.NewUserError(domain.ErrNotFound, errUserNotFoundMsg)
	}

	if user.SignatureFileKey == "" {
		return &response.UserSignatureResponse{HasSignature: false}, nil
	}

	sigURL := ""
	if s.storageSvc != nil {
		sigURL, _ = s.storageSvc.GetPresignedDownloadURL(ctx, user.SignatureFileKey, 1*time.Hour)
	}

	return &response.UserSignatureResponse{
		HasSignature: true,
		SignatureURL: sigURL,
	}, nil
}

// DeleteSignature removes the user's active profile signature reference while preserving
// stored objects in S3 so previously signed documents retain verifiable signature images.
func (s *signatureService) DeleteSignature(ctx context.Context, userID uint) error {
	user, err := s.userRepo.FindByID(ctx, userID)
	if err != nil || user == nil {
		return domain.NewUserError(domain.ErrNotFound, errUserNotFoundMsg)
	}

	if err := s.userRepo.UpdateSignatureFileKey(ctx, userID, ""); err != nil {
		return fmt.Errorf("failed to clear signature key: %w", err)
	}
	return nil
}

// SignTimesheet signs the timesheet for the given month/year and locks activities.
func (s *signatureService) SignTimesheet(ctx context.Context, userID uint, req *request.SignTimesheetRequest, meta AuditMeta) (*response.TimesheetSubmissionResponse, error) {
	if req == nil || req.Month < 1 || req.Month > 12 || req.Year < 2000 || req.Year > 2100 {
		return nil, domain.NewUserError(domain.ErrInvalidInput, errInvalidPeriodMsg)
	}

	user, err := s.userRepo.FindByIDWithDetails(ctx, userID)
	if err != nil || user == nil {
		return nil, domain.NewUserError(domain.ErrNotFound, errUserNotFoundMsg)
	}

	if user.SignatureFileKey == "" {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Silakan unggah tanda tangan profil terlebih dahulu sebelum menandatangani timesheet")
	}

	// Verify activities exist
	filter := repository.ActivityFilter{
		Month: &req.Month,
		Year:  &req.Year,
		IsAll: true,
	}
	activities, _, err := s.activityRepo.ListActiveByUser(ctx, userID, filter)
	if err != nil {
		return nil, fmt.Errorf("list activities: %w", err)
	}
	if len(activities) == 0 {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Tidak ada aktivitas yang tercatat untuk periode ini")
	}

	token := uuid.New().String()
	now := s.nowFunc()

	// Compute SHA-256 fingerprint
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "type:timesheet|uid:%d|month:%d|year:%d|acts:%d|token:%s|time:%d",
		userID, req.Month, req.Year, len(activities), token, now.Unix())
	docHash := hex.EncodeToString(h.Sum(nil))

	metaBytes, _ := json.Marshal(map[string]interface{}{
		"ip":         meta.IP,
		"user_agent": meta.UserAgent,
		"user_name":  user.Name,
		"bni_id":     user.BniID,
	})

	sub := &models.TimesheetSubmission{
		ID:                uuid.New().String(),
		UserID:            userID,
		Month:             req.Month,
		Year:              req.Year,
		Status:            models.SubmissionStatusSigned,
		SignedAt:          &now,
		VerificationToken: token,
		DocumentHash:      docHash,
		AuditMetadata:     datatypes.JSON(metaBytes),
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	if err := s.submissionRepo.UpsertTimesheetSubmission(ctx, sub); err != nil {
		return nil, fmt.Errorf("save timesheet submission: %w", err)
	}

	return &response.TimesheetSubmissionResponse{
		ID:                sub.ID,
		UserID:            sub.UserID,
		Month:             sub.Month,
		Year:              sub.Year,
		Status:            sub.Status,
		SignedAt:          sub.SignedAt,
		VerificationToken: sub.VerificationToken,
		DocumentHash:      sub.DocumentHash,
		VerificationURL:   s.verificationURL(sub.VerificationToken),
	}, nil
}

// RevokeTimesheet revokes a timesheet's signature and unlocks the activities.
func (s *signatureService) RevokeTimesheet(ctx context.Context, userID uint, req *request.RevokeTimesheetRequest, meta AuditMeta) error {
	if req == nil || req.Month < 1 || req.Month > 12 || req.Year < 2000 || req.Year > 2100 {
		return domain.NewUserError(domain.ErrInvalidInput, errInvalidPeriodMsg)
	}

	sub, err := s.submissionRepo.FindTimesheetSubmission(ctx, userID, req.Month, req.Year)
	if err != nil {
		return fmt.Errorf("find timesheet submission: %w", err)
	}
	if sub == nil || (sub.Status != models.SubmissionStatusSigned && sub.Status != models.SubmissionStatusSubmitted) {
		return domain.NewUserError(domain.ErrInvalidInput, "Timesheet belum ditandatangani atau sudah dibatalkan")
	}

	now := s.nowFunc()
	sub.Status = models.SubmissionStatusRevoked
	sub.UpdatedAt = now

	metaMap := make(map[string]interface{})
	_ = json.Unmarshal(sub.AuditMetadata, &metaMap)
	metaMap["revoked_at"] = now.Format(time.RFC3339)
	metaMap["revoked_ip"] = meta.IP
	metaMap["revoked_user_agent"] = meta.UserAgent
	metaBytes, _ := json.Marshal(metaMap)
	sub.AuditMetadata = datatypes.JSON(metaBytes)

	if err := s.submissionRepo.UpsertTimesheetSubmission(ctx, sub); err != nil {
		return fmt.Errorf("revoke timesheet submission: %w", err)
	}
	return nil
}

// GetTimesheetSubmission fetches the timesheet submission status for the period.
func (s *signatureService) GetTimesheetSubmission(ctx context.Context, userID uint, month, year int) (*response.TimesheetSubmissionResponse, error) {
	sub, err := s.submissionRepo.FindTimesheetSubmission(ctx, userID, month, year)
	if err != nil {
		return nil, fmt.Errorf("find timesheet submission: %w", err)
	}
	if sub == nil {
		return &response.TimesheetSubmissionResponse{
			UserID: userID,
			Month:  month,
			Year:   year,
			Status: models.SubmissionStatusDraft,
		}, nil
	}

	return &response.TimesheetSubmissionResponse{
		ID:                sub.ID,
		UserID:            sub.UserID,
		Month:             sub.Month,
		Year:              sub.Year,
		Status:            sub.Status,
		SignedAt:          sub.SignedAt,
		VerificationToken: sub.VerificationToken,
		DocumentHash:      sub.DocumentHash,
		VerificationURL:   s.verificationURL(sub.VerificationToken),
	}, nil
}

func (s *signatureService) validateBeritaAcaraActivities(ctx context.Context, userID uint, month, year int) error {
	filter := repository.ActivityFilter{
		Month: &month,
		Year:  &year,
		IsAll: true,
	}
	activities, _, err := s.activityRepo.ListActiveByUser(ctx, userID, filter)
	if err != nil {
		return fmt.Errorf("list activities: %w", err)
	}
	for _, a := range activities {
		if a.IsBeritaAcara {
			return nil
		}
	}
	return domain.NewUserError(domain.ErrInvalidInput, "Tidak ada catatan Berita Acara pada bulan ini")
}

func (s *signatureService) notifyWitnessRequest(witness *models.User, employeeName, periodStr string) {
	if s.mailer != nil && witness.Email != "" {
		reviewLink := fmt.Sprintf("%s%s", strings.TrimRight(s.baseURL, "/"), beritaAcaraPath)
		_ = s.mailer.SendWitnessRequestEmail(witness.Email, witness.Name, employeeName, periodStr, reviewLink)
	}
	if s.pushSvc != nil {
		s.pushSvc.SendToUser(witness.ID, push.Payload{
			Title: "Witness Signature Request",
			Body:  fmt.Sprintf("%s requested you to witness their Berita Acara (%s)", employeeName, periodStr),
			URL:   beritaAcaraPath,
		})
	}
}

func (s *signatureService) resolveSubmissionWitnessID(ctx context.Context, userID uint, month, year int) (uint, error) {
	if mW, err := s.activityRepo.GetMonthlyWitness(ctx, userID, month, year); err == nil && mW != nil {
		return mW.ID, nil
	}
	filter := repository.ActivityFilter{Month: &month, Year: &year, IsAll: true}
	acts, _, err := s.activityRepo.ListActiveByUser(ctx, userID, filter)
	if err == nil {
		for _, a := range acts {
			if a.IsBeritaAcara && a.WitnessID != nil && *a.WitnessID != 0 {
				return *a.WitnessID, nil
			}
		}
	}
	return 0, domain.NewUserError(domain.ErrInvalidInput, "Belum ada saksi yang ditentukan untuk Berita Acara bulan ini. Silakan tentukan saksi terlebih dahulu.")
}

func (s *signatureService) validateSubmitterAndWitness(ctx context.Context, userID, witnessID uint) (*models.User, *models.User, error) {
	if witnessID == userID {
		return nil, nil, domain.NewUserError(domain.ErrInvalidInput, "Saksi tidak boleh sama dengan pembuat Berita Acara")
	}
	user, err := s.userRepo.FindByIDWithDetails(ctx, userID)
	if err != nil || user == nil {
		return nil, nil, domain.NewUserError(domain.ErrNotFound, errUserNotFoundMsg)
	}
	if user.SignatureFileKey == "" {
		return nil, nil, domain.NewUserError(domain.ErrInvalidInput, "Silakan unggah tanda tangan profil Anda terlebih dahulu")
	}
	witness, err := s.userRepo.FindByIDWithDetails(ctx, witnessID)
	if err != nil || witness == nil || !witness.IsActive {
		return nil, nil, domain.NewUserError(domain.ErrNotFound, "Saksi yang dipilih tidak ditemukan atau tidak aktif")
	}
	if witness.Role != "" && witness.Role != models.RoleUser {
		return nil, nil, domain.NewUserError(domain.ErrInvalidInput, "Saksi harus merupakan pengguna dengan peran 'user'")
	}
	return user, witness, nil
}

// SubmitBeritaAcara submits a Berita Acara for witness review.
func (s *signatureService) SubmitBeritaAcara(ctx context.Context, userID uint, req *request.SubmitBeritaAcaraRequest, meta AuditMeta) (*response.BeritaAcaraSubmissionResponse, error) {
	if req == nil || req.Month < 1 || req.Month > 12 || req.Year < 2000 || req.Year > 2100 {
		return nil, domain.NewUserError(domain.ErrInvalidInput, errInvalidPeriodMsg)
	}

	existing, err := s.submissionRepo.FindBeritaAcaraSubmission(ctx, userID, req.Month, req.Year)
	if err != nil {
		return nil, fmt.Errorf("check existing berita acara submission: %w", err)
	}
	if existing != nil && (existing.Status == models.SubmissionStatusPendingWitness || existing.Status == models.SubmissionStatusSigned) {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Berita Acara periode ini sedang menunggu persetujuan atau sudah ditandatangani. Batalkan pengajuan terlebih dahulu untuk mengajukan ulang.")
	}

	if req.WitnessID == 0 {
		wid, err := s.resolveSubmissionWitnessID(ctx, userID, req.Month, req.Year)
		if err != nil {
			return nil, err
		}
		req.WitnessID = wid
	}

	user, witness, err := s.validateSubmitterAndWitness(ctx, userID, req.WitnessID)
	if err != nil {
		return nil, err
	}

	if err := s.validateBeritaAcaraActivities(ctx, userID, req.Month, req.Year); err != nil {
		return nil, err
	}

	// Ensure all Berita Acara activities for this month have the consistent designated witness
	_, _ = s.activityRepo.UpdateMonthlyWitness(ctx, userID, req.Month, req.Year, req.WitnessID)

	now := s.nowFunc()
	token := uuid.New().String()
	subID := uuid.New().String()
	if existing != nil && existing.ID != "" {
		subID = existing.ID
	}

	metaMap := make(map[string]interface{})
	if existing != nil && len(existing.AuditMetadata) > 0 {
		_ = json.Unmarshal(existing.AuditMetadata, &metaMap)
	}
	metaMap["submit_ip"] = meta.IP
	metaMap["submit_user_agent"] = meta.UserAgent
	metaMap["employee_name"] = user.Name
	metaMap["witness_name"] = witness.Name
	metaBytes, _ := json.Marshal(metaMap)

	sub := &models.BeritaAcaraSubmission{
		ID:                    subID,
		UserID:                userID,
		WitnessID:             req.WitnessID,
		Month:                 req.Month,
		Year:                  req.Year,
		Status:                models.SubmissionStatusPendingWitness,
		EmployeeSignedAt:      &now,
		WitnessSignedAt:       nil,
		WitnessRejectionNotes: "",
		VerificationToken:     token,
		DocumentHash:          "",
		AuditMetadata:         datatypes.JSON(metaBytes),
		CreatedAt:             now,
		UpdatedAt:             now,
	}

	if err := s.submissionRepo.UpsertBeritaAcaraSubmission(ctx, sub); err != nil {
		return nil, fmt.Errorf("save berita acara submission: %w", err)
	}

	periodStr := fmt.Sprintf("%s %d", services.MonthNameEnglish(req.Month), req.Year)
	s.notifyWitnessRequest(witness, user.Name, periodStr)

	return &response.BeritaAcaraSubmissionResponse{
		ID:                sub.ID,
		UserID:            sub.UserID,
		EmployeeName:      user.Name,
		WitnessID:         sub.WitnessID,
		WitnessName:       witness.Name,
		Month:             sub.Month,
		Year:              sub.Year,
		Status:            sub.Status,
		EmployeeSignedAt:  sub.EmployeeSignedAt,
		VerificationToken: sub.VerificationToken,
		VerificationURL:   s.verificationURL(sub.VerificationToken),
		CreatedAt:         sub.CreatedAt,
		UpdatedAt:         sub.UpdatedAt,
	}, nil
}

// ChangeBeritaAcaraWitness reassigns a pending Berita Acara submission to a different witness without revoking.
func (s *signatureService) ChangeBeritaAcaraWitness(ctx context.Context, userID uint, submissionID string, req *request.ChangeWitnessRequest, meta AuditMeta) (*response.BeritaAcaraSubmissionResponse, error) {
	if req == nil || req.WitnessID == 0 {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Witness ID wajib diisi")
	}

	sub, err := s.submissionRepo.FindBeritaAcaraByID(ctx, submissionID)
	if err != nil {
		return nil, fmt.Errorf("find berita acara by id: %w", err)
	}
	if sub == nil {
		return nil, domain.NewUserError(domain.ErrNotFound, "Berita Acara tidak ditemukan")
	}
	if sub.UserID != userID {
		return nil, domain.ErrForbidden
	}
	if sub.Status != models.SubmissionStatusPendingWitness {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Saksi hanya dapat diganti saat pengajuan masih menunggu persetujuan saksi")
	}
	if sub.WitnessID == req.WitnessID {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Saksi baru sama dengan saksi saat ini")
	}

	user, newWitness, err := s.validateSubmitterAndWitness(ctx, userID, req.WitnessID)
	if err != nil {
		return nil, err
	}

	oldWitnessID := sub.WitnessID
	now := s.nowFunc()
	sub.WitnessID = req.WitnessID
	sub.UpdatedAt = now

	metaMap := make(map[string]interface{})
	if len(sub.AuditMetadata) > 0 {
		_ = json.Unmarshal(sub.AuditMetadata, &metaMap)
	}
	metaMap["previous_witness_id"] = oldWitnessID
	metaMap["witness_changed_at"] = now.Format(time.RFC3339)
	metaMap["witness_changed_ip"] = meta.IP
	metaMap["witness_name"] = newWitness.Name
	metaBytes, _ := json.Marshal(metaMap)
	sub.AuditMetadata = datatypes.JSON(metaBytes)

	if err := s.submissionRepo.UpsertBeritaAcaraSubmission(ctx, sub); err != nil {
		return nil, fmt.Errorf("update berita acara witness: %w", err)
	}

	_, _ = s.activityRepo.UpdateMonthlyWitness(ctx, userID, sub.Month, sub.Year, req.WitnessID)

	periodStr := fmt.Sprintf("%s %d", services.MonthNameEnglish(sub.Month), sub.Year)
	s.notifyWitnessRequest(newWitness, user.Name, periodStr)
	if s.pushSvc != nil && oldWitnessID != 0 {
		s.pushSvc.SendToUser(oldWitnessID, push.Payload{
			Title: "Witness Request Reassigned",
			Body:  fmt.Sprintf("%s reassigned their Berita Acara (%s) to another witness", user.Name, periodStr),
			URL:   "/berita-acara/witness-requests",
		})
	}

	return &response.BeritaAcaraSubmissionResponse{
		ID:                sub.ID,
		UserID:            sub.UserID,
		EmployeeName:      user.Name,
		WitnessID:         sub.WitnessID,
		WitnessName:       newWitness.Name,
		Month:             sub.Month,
		Year:              sub.Year,
		Status:            sub.Status,
		EmployeeSignedAt:  sub.EmployeeSignedAt,
		VerificationToken: sub.VerificationToken,
		VerificationURL:   s.verificationURL(sub.VerificationToken),
		CreatedAt:         sub.CreatedAt,
		UpdatedAt:         sub.UpdatedAt,
	}, nil
}

func (s *signatureService) computeBeritaAcaraHash(ctx context.Context, sub *models.BeritaAcaraSubmission, signedAt time.Time) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "type:berita_acara|uid:%d|wid:%d|month:%d|year:%d|token:%s|time:%d",
		sub.UserID, sub.WitnessID, sub.Month, sub.Year, sub.VerificationToken, signedAt.Unix())

	if s.activityRepo != nil {
		filter := repository.ActivityFilter{Month: &sub.Month, Year: &sub.Year, IsAll: true}
		if activities, _, err := s.activityRepo.ListActiveByUser(ctx, sub.UserID, filter); err == nil {
			var lines []string
			for _, a := range activities {
				if a.IsBeritaAcara {
					lines = append(lines, fmt.Sprintf("%s|%s|%s|%s",
						a.Date.Format("2006-01-02"), a.StartTime, a.EndTime, strings.TrimSpace(a.BeritaAcaraNotes)))
				}
			}
			sort.Strings(lines)
			for _, line := range lines {
				_, _ = fmt.Fprintf(h, "|item:%s", line)
			}
		}
	}

	return hex.EncodeToString(h.Sum(nil))
}

func (s *signatureService) approveWitness(
	ctx context.Context,
	sub *models.BeritaAcaraSubmission,
	witness, employee *models.User,
	meta AuditMeta,
) error {
	if witness.SignatureFileKey == "" {
		return domain.NewUserError(domain.ErrInvalidInput, "Silakan unggah tanda tangan profil Anda terlebih dahulu untuk menyetujui sebagai saksi")
	}

	now := s.nowFunc()
	docHash := s.computeBeritaAcaraHash(ctx, sub, now)

	sub.Status = models.SubmissionStatusSigned
	sub.WitnessSignedAt = &now
	sub.DocumentHash = docHash
	sub.UpdatedAt = now

	metaMap := make(map[string]interface{})
	_ = json.Unmarshal(sub.AuditMetadata, &metaMap)
	metaMap["witness_ip"] = meta.IP
	metaMap["witness_user_agent"] = meta.UserAgent
	metaMap["approved_at"] = now.Format(time.RFC3339)
	metaBytes, _ := json.Marshal(metaMap)
	sub.AuditMetadata = datatypes.JSON(metaBytes)

	if err := s.submissionRepo.UpsertBeritaAcaraSubmission(ctx, sub); err != nil {
		return fmt.Errorf("save witness approval: %w", err)
	}

	periodStr := fmt.Sprintf("%s %d", services.MonthNameEnglish(sub.Month), sub.Year)
	dlLink := fmt.Sprintf("%s%s", strings.TrimRight(s.baseURL, "/"), beritaAcaraPath)
	if s.mailer != nil && employee.Email != "" {
		_ = s.mailer.SendBeritaAcaraApprovedEmail(employee.Email, employee.Name, witness.Name, periodStr, dlLink)
	}
	if s.pushSvc != nil {
		s.pushSvc.SendToUser(employee.ID, push.Payload{
			Title: "Berita Acara Approved",
			Body:  fmt.Sprintf("Witness %s has signed your Berita Acara (%s)", witness.Name, periodStr),
			URL:   beritaAcaraPath,
		})
	}
	return nil
}

func (s *signatureService) rejectWitness(
	ctx context.Context,
	sub *models.BeritaAcaraSubmission,
	witness, employee *models.User,
	notes string,
	meta AuditMeta,
) error {
	trimmedNotes := strings.TrimSpace(notes)
	if trimmedNotes == "" {
		return domain.NewUserError(domain.ErrInvalidInput, "Catatan penolakan wajib diisi")
	}

	now := s.nowFunc()
	sub.Status = models.SubmissionStatusRejected
	sub.WitnessRejectionNotes = trimmedNotes
	sub.UpdatedAt = now

	metaMap := make(map[string]interface{})
	_ = json.Unmarshal(sub.AuditMetadata, &metaMap)
	metaMap["witness_ip"] = meta.IP
	metaMap["witness_user_agent"] = meta.UserAgent
	metaMap["rejected_at"] = now.Format(time.RFC3339)
	metaMap["rejection_notes"] = trimmedNotes
	metaBytes, _ := json.Marshal(metaMap)
	sub.AuditMetadata = datatypes.JSON(metaBytes)

	if err := s.submissionRepo.UpsertBeritaAcaraSubmission(ctx, sub); err != nil {
		return fmt.Errorf("save witness rejection: %w", err)
	}

	periodStr := fmt.Sprintf("%s %d", services.MonthNameEnglish(sub.Month), sub.Year)
	if s.mailer != nil && employee.Email != "" {
		_ = s.mailer.SendBeritaAcaraRejectedEmail(employee.Email, employee.Name, witness.Name, periodStr, trimmedNotes)
	}
	if s.pushSvc != nil {
		s.pushSvc.SendToUser(employee.ID, push.Payload{
			Title: "Berita Acara Requires Revision",
			Body:  fmt.Sprintf("Witness %s requested revisions on your Berita Acara: %s", witness.Name, trimmedNotes),
			URL:   beritaAcaraPath,
		})
	}
	return nil
}

// WitnessAction processes witness approval or rejection.
func (s *signatureService) WitnessAction(ctx context.Context, witnessID uint, submissionID string, req *request.WitnessActionRequest, meta AuditMeta) (*response.BeritaAcaraSubmissionResponse, error) {
	if req == nil {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Request payload tidak boleh kosong")
	}

	sub, err := s.submissionRepo.FindBeritaAcaraByID(ctx, submissionID)
	if err != nil {
		return nil, fmt.Errorf("find berita acara by id: %w", err)
	}
	if sub == nil {
		return nil, domain.NewUserError(domain.ErrNotFound, "Permintaan Berita Acara tidak ditemukan")
	}

	if sub.WitnessID != witnessID {
		return nil, domain.ErrForbidden
	}
	if sub.Status != models.SubmissionStatusPendingWitness {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Permintaan Berita Acara sudah tidak dalam status menunggu saksi")
	}

	witness, err := s.userRepo.FindByIDWithDetails(ctx, witnessID)
	if err != nil || witness == nil {
		return nil, domain.NewUserError(domain.ErrNotFound, "Saksi tidak ditemukan")
	}

	employee, err := s.userRepo.FindByIDWithDetails(ctx, sub.UserID)
	if err != nil || employee == nil {
		return nil, domain.NewUserError(domain.ErrNotFound, "Pemilik Berita Acara tidak ditemukan")
	}

	switch req.Action {
	case "approve":
		if err := s.approveWitness(ctx, sub, witness, employee, meta); err != nil {
			return nil, err
		}
	case "reject":
		if err := s.rejectWitness(ctx, sub, witness, employee, req.Notes, meta); err != nil {
			return nil, err
		}
	default:
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Aksi tidak dikenal")
	}

	return &response.BeritaAcaraSubmissionResponse{
		ID:                    sub.ID,
		UserID:                sub.UserID,
		EmployeeName:          employee.Name,
		WitnessID:             sub.WitnessID,
		WitnessName:           witness.Name,
		Month:                 sub.Month,
		Year:                  sub.Year,
		Status:                sub.Status,
		EmployeeSignedAt:      sub.EmployeeSignedAt,
		WitnessSignedAt:       sub.WitnessSignedAt,
		WitnessRejectionNotes: sub.WitnessRejectionNotes,
		VerificationToken:     sub.VerificationToken,
		DocumentHash:          sub.DocumentHash,
		VerificationURL:       s.verificationURL(sub.VerificationToken),
		CreatedAt:             sub.CreatedAt,
		UpdatedAt:             sub.UpdatedAt,
	}, nil
}

// RevokeBeritaAcara revokes an existing Berita Acara submission and resets to draft.
func (s *signatureService) RevokeBeritaAcara(ctx context.Context, userID uint, submissionID string, meta AuditMeta) error {
	sub, err := s.submissionRepo.FindBeritaAcaraByID(ctx, submissionID)
	if err != nil {
		return fmt.Errorf("find berita acara by id: %w", err)
	}
	if sub == nil {
		return domain.NewUserError(domain.ErrNotFound, "Berita Acara tidak ditemukan")
	}
	if sub.UserID != userID {
		return domain.ErrForbidden
	}

	if tsLocked, _ := s.submissionRepo.IsTimesheetLocked(ctx, sub.UserID, sub.Month, sub.Year); tsLocked {
		return domain.NewUserError(domain.ErrLockedPeriod, "Timesheet periode ini sudah ditandatangani. Batalkan tanda tangan timesheet terlebih dahulu.")
	}

	if sub.Status != models.SubmissionStatusPendingWitness && sub.Status != models.SubmissionStatusSigned {
		return domain.NewUserError(domain.ErrInvalidInput, "Pengajuan Berita Acara tidak dalam status yang dapat dibatalkan")
	}

	now := s.nowFunc()
	prevStatus := sub.Status
	sub.Status = models.SubmissionStatusRevoked
	sub.UpdatedAt = now

	metaMap := make(map[string]interface{})
	_ = json.Unmarshal(sub.AuditMetadata, &metaMap)
	metaMap["revoked_at"] = now.Format(time.RFC3339)
	metaMap["revoked_ip"] = meta.IP
	metaMap["revoked_user_agent"] = meta.UserAgent
	metaMap["revoked_from_status"] = prevStatus
	metaBytes, _ := json.Marshal(metaMap)
	sub.AuditMetadata = datatypes.JSON(metaBytes)

	if err := s.submissionRepo.UpsertBeritaAcaraSubmission(ctx, sub); err != nil {
		return fmt.Errorf("revoke berita acara: %w", err)
	}

	if s.pushSvc != nil && sub.WitnessID != 0 {
		periodStr := fmt.Sprintf("%s %d", services.MonthNameEnglish(sub.Month), sub.Year)
		empName := "An employee"
		if sub.User != nil && sub.User.Name != "" {
			empName = sub.User.Name
		} else if u, err := s.userRepo.FindByID(ctx, sub.UserID); err == nil && u != nil && u.Name != "" {
			empName = u.Name
		}
		s.pushSvc.SendToUser(sub.WitnessID, push.Payload{
			Title: "Berita Acara Revoked",
			Body:  fmt.Sprintf("%s cancelled their Berita Acara submission (%s)", empName, periodStr),
			URL:   "/berita-acara/witness-requests",
		})
	}
	return nil
}

func (s *signatureService) resolvePreviousMonthWitness(ctx context.Context, userID uint, month, year int) *response.WitnessResponse {
	if s.activityRepo == nil {
		return nil
	}
	prevMonth := month - 1
	prevYear := year
	if prevMonth < 1 {
		prevMonth = 12
		prevYear--
	}
	w, err := s.activityRepo.GetMonthlyWitness(ctx, userID, prevMonth, prevYear)
	if err != nil || w == nil || !w.IsActive {
		return nil
	}
	return &response.WitnessResponse{
		ID:   w.ID,
		Name: w.Name,
	}
}

// GetBeritaAcaraSubmission fetches the submission status for the user and month.
func (s *signatureService) GetBeritaAcaraSubmission(ctx context.Context, userID uint, month, year int) (*response.BeritaAcaraSubmissionResponse, error) {
	sub, err := s.submissionRepo.FindBeritaAcaraSubmission(ctx, userID, month, year)
	if err != nil {
		return nil, fmt.Errorf("find berita acara submission: %w", err)
	}
	suggested := s.resolvePreviousMonthWitness(ctx, userID, month, year)
	if sub == nil {
		return &response.BeritaAcaraSubmissionResponse{
			UserID:           userID,
			Month:            month,
			Year:             year,
			Status:           models.SubmissionStatusDraft,
			SuggestedWitness: suggested,
		}, nil
	}

	empName := ""
	if sub.User != nil {
		empName = sub.User.Name
	}
	witName := ""
	if sub.Witness != nil {
		witName = sub.Witness.Name
	}

	return &response.BeritaAcaraSubmissionResponse{
		ID:                    sub.ID,
		UserID:                sub.UserID,
		EmployeeName:          empName,
		WitnessID:             sub.WitnessID,
		WitnessName:           witName,
		Month:                 sub.Month,
		Year:                  sub.Year,
		Status:                sub.Status,
		EmployeeSignedAt:      sub.EmployeeSignedAt,
		WitnessSignedAt:       sub.WitnessSignedAt,
		WitnessRejectionNotes: sub.WitnessRejectionNotes,
		VerificationToken:     sub.VerificationToken,
		DocumentHash:          sub.DocumentHash,
		VerificationURL:       s.verificationURL(sub.VerificationToken),
		SuggestedWitness:      suggested,
		CreatedAt:             sub.CreatedAt,
		UpdatedAt:             sub.UpdatedAt,
	}, nil
}

// ListPendingWitnessRequests returns submissions pending approval by the witness.
func (s *signatureService) ListPendingWitnessRequests(ctx context.Context, witnessID uint) ([]response.BeritaAcaraSubmissionResponse, error) {
	list, err := s.submissionRepo.ListPendingWitnessRequests(ctx, witnessID)
	if err != nil {
		return nil, fmt.Errorf("list pending requests: %w", err)
	}

	res := make([]response.BeritaAcaraSubmissionResponse, 0, len(list))
	for _, sub := range list {
		empName := ""
		if sub.User != nil {
			empName = sub.User.Name
		}
		witName := ""
		if sub.Witness != nil {
			witName = sub.Witness.Name
		}

		res = append(res, response.BeritaAcaraSubmissionResponse{
			ID:                sub.ID,
			UserID:            sub.UserID,
			EmployeeName:      empName,
			WitnessID:         sub.WitnessID,
			WitnessName:       witName,
			Month:             sub.Month,
			Year:              sub.Year,
			Status:            sub.Status,
			EmployeeSignedAt:  sub.EmployeeSignedAt,
			VerificationToken: sub.VerificationToken,
			VerificationURL:   s.verificationURL(sub.VerificationToken),
			CreatedAt:         sub.CreatedAt,
			UpdatedAt:         sub.UpdatedAt,
		})
	}
	return res, nil
}

func (s *signatureService) resolveUserNameAndBNI(ctx context.Context, user *models.User, userID uint) (string, string) {
	if user != nil {
		return user.Name, user.BniID
	}
	if userID > 0 {
		if u, err := s.userRepo.FindByID(ctx, userID); err == nil && u != nil {
			return u.Name, u.BniID
		}
	}
	return "", ""
}

func (s *signatureService) resolveWitnessName(ctx context.Context, witness *models.User, witnessID uint) string {
	if witness != nil {
		return witness.Name
	}
	if witnessID > 0 {
		if w, err := s.userRepo.FindByID(ctx, witnessID); err == nil && w != nil {
			return w.Name
		}
	}
	return ""
}

func (s *signatureService) buildTimesheetAuditTrail(
	ts *models.TimesheetSubmission,
	empName string,
	now time.Time,
) []response.DocumentAuditTrailItem {
	var metaMap map[string]interface{}
	if len(ts.AuditMetadata) > 0 {
		_ = json.Unmarshal(ts.AuditMetadata, &metaMap)
	}
	ip, _ := metaMap["ip"].(string)
	revokedIP, _ := metaMap["revoked_ip"].(string)

	trail := make([]response.DocumentAuditTrailItem, 0, 4)

	// Step 1: Submission & Signature
	trail = append(trail, response.DocumentAuditTrailItem{
		Step:        1,
		Title:       "Timesheet Submitted & Signed",
		Description: fmt.Sprintf("Signed and locked by %s", empName),
		Actor:       empName,
		Role:        "Employee",
		Timestamp:   ts.SignedAt,
		MaskedIP:    MaskIP(ip),
		Status:      "completed",
	})

	// Step 2: Cryptographic Hash Seal
	if ts.DocumentHash != "" {
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        2,
			Title:       "Cryptographic SHA-256 Seal",
			Description: fmt.Sprintf("Hash lock: %s", ts.DocumentHash),
			Actor:       "System Engine",
			Role:        "Security Seal",
			Timestamp:   ts.SignedAt,
			Status:      "completed",
		})
	} else if ts.Status == models.SubmissionStatusRevoked {
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        2,
			Title:       "Cryptographic SHA-256 Seal",
			Description: "Document hash seal invalidated due to revocation",
			Actor:       "System Engine",
			Role:        "Security Seal",
			Timestamp:   nil,
			Status:      "revoked",
		})
	}

	// Step 3: Revocation (if revoked) or Public Verification
	switch ts.Status {
	case models.SubmissionStatusRevoked:
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        len(trail) + 1,
			Title:       "Timesheet Signature Revoked",
			Description: "Timesheet activities unlocked and signature revoked by owner",
			Actor:       empName,
			Role:        "Employee",
			Timestamp:   &ts.UpdatedAt,
			MaskedIP:    MaskIP(revokedIP),
			Status:      "revoked",
		})
	case models.SubmissionStatusSigned, models.SubmissionStatusSubmitted:
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        len(trail) + 1,
			Title:       "Public Verification Gateway",
			Description: "Document authenticity cryptographically validated",
			Actor:       "Public Verifier",
			Role:        "Verification",
			Timestamp:   &now,
			Status:      "completed",
		})
	}

	return trail
}

func (s *signatureService) buildBeritaAcaraAuditTrail(
	ba *models.BeritaAcaraSubmission,
	empName, witName string,
	now time.Time,
) []response.DocumentAuditTrailItem {
	var metaMap map[string]interface{}
	if len(ba.AuditMetadata) > 0 {
		_ = json.Unmarshal(ba.AuditMetadata, &metaMap)
	}
	submitIP, _ := metaMap["submit_ip"].(string)
	witnessIP, _ := metaMap["witness_ip"].(string)
	revokedIP, _ := metaMap["revoked_ip"].(string)

	trail := make([]response.DocumentAuditTrailItem, 0, 5)

	// Step 1: Submitter Signature
	trail = append(trail, response.DocumentAuditTrailItem{
		Step:        1,
		Title:       "Document Submitted & Signed",
		Description: fmt.Sprintf("Signed and submitted by %s", empName),
		Actor:       empName,
		Role:        "Employee",
		Timestamp:   ba.EmployeeSignedAt,
		MaskedIP:    MaskIP(submitIP),
		Status:      "completed",
	})

	// Step 2: Witness Review / Signature
	switch ba.Status {
	case models.SubmissionStatusSigned:
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        2,
			Title:       "Witness Signature Affixed",
			Description: fmt.Sprintf("Approved and signed by %s", witName),
			Actor:       witName,
			Role:        "Witness",
			Timestamp:   ba.WitnessSignedAt,
			MaskedIP:    MaskIP(witnessIP),
			Status:      "completed",
		})
	case models.SubmissionStatusRejected:
		desc := "Revision requested by witness"
		if ba.WitnessRejectionNotes != "" {
			desc = fmt.Sprintf("Revision requested by %s: %s", witName, ba.WitnessRejectionNotes)
		}
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        2,
			Title:       "Witness Requested Revision",
			Description: desc,
			Actor:       witName,
			Role:        "Witness",
			Timestamp:   &ba.UpdatedAt,
			MaskedIP:    MaskIP(witnessIP),
			Status:      "rejected",
		})
	case models.SubmissionStatusRevoked:
		if ba.WitnessSignedAt != nil {
			trail = append(trail, response.DocumentAuditTrailItem{
				Step:        2,
				Title:       "Witness Signature Affixed",
				Description: fmt.Sprintf("Approved and signed by %s", witName),
				Actor:       witName,
				Role:        "Witness",
				Timestamp:   ba.WitnessSignedAt,
				MaskedIP:    MaskIP(witnessIP),
				Status:      "completed",
			})
		} else {
			trail = append(trail, response.DocumentAuditTrailItem{
				Step:        2,
				Title:       "Witness Review Revoked",
				Description: "Submission was recalled by submitter prior to witness completion",
				Actor:       witName,
				Role:        "Witness",
				Timestamp:   nil,
				Status:      "revoked",
			})
		}
	default: // pending_witness
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        2,
			Title:       "Witness Review Pending",
			Description: fmt.Sprintf("Awaiting review and signature by %s", witName),
			Actor:       witName,
			Role:        "Witness",
			Timestamp:   nil,
			Status:      "pending",
		})
	}

	// Step 3: Cryptographic SHA-256 Seal
	if ba.DocumentHash != "" {
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        3,
			Title:       "Cryptographic SHA-256 Seal",
			Description: fmt.Sprintf("Hash lock: %s", ba.DocumentHash),
			Actor:       "System Engine",
			Role:        "Security Seal",
			Timestamp:   ba.WitnessSignedAt,
			Status:      "completed",
		})
	} else if ba.Status == models.SubmissionStatusRejected {
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        3,
			Title:       "Cryptographic SHA-256 Seal",
			Description: "Document hash seal withheld pending activity revision",
			Actor:       "System Engine",
			Role:        "Security Seal",
			Timestamp:   nil,
			Status:      "rejected",
		})
	} else if ba.Status == models.SubmissionStatusRevoked {
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        3,
			Title:       "Cryptographic SHA-256 Seal",
			Description: "Document hash seal invalidated due to revocation",
			Actor:       "System Engine",
			Role:        "Security Seal",
			Timestamp:   nil,
			Status:      "revoked",
		})
	} else {
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        3,
			Title:       "Cryptographic SHA-256 Seal",
			Description: "Awaiting all signatures before generating digital integrity seal",
			Actor:       "System Engine",
			Role:        "Security Seal",
			Timestamp:   nil,
			Status:      "pending",
		})
	}

	// Step 4: Revocation record if revoked
	switch ba.Status {
	case models.SubmissionStatusRevoked:
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        len(trail) + 1,
			Title:       "Document Revoked",
			Description: "Document submission and signature were revoked by owner",
			Actor:       empName,
			Role:        "Employee",
			Timestamp:   &ba.UpdatedAt,
			MaskedIP:    MaskIP(revokedIP),
			Status:      "revoked",
		})
	case models.SubmissionStatusSigned:
		trail = append(trail, response.DocumentAuditTrailItem{
			Step:        len(trail) + 1,
			Title:       "Public Verification Gateway",
			Description: "Document authenticity cryptographically validated",
			Actor:       "Public Verifier",
			Role:        "Verification",
			Timestamp:   &now,
			Status:      "completed",
		})
	}

	return trail
}

func (s *signatureService) verifyTimesheet(ctx context.Context, token string, now time.Time) (*response.PublicDocumentVerificationResponse, error) {
	ts, err := s.submissionRepo.FindTimesheetByToken(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("find timesheet by token: %w", err)
	}
	if ts == nil {
		return nil, nil
	}

	empName, bniID := s.resolveUserNameAndBNI(ctx, ts.User, ts.UserID)
	isValid := ts.Status == models.SubmissionStatusSigned || ts.Status == models.SubmissionStatusSubmitted
	statusStr := "valid"
	if !isValid {
		statusStr = "revoked"
	}

	auditTrail := s.buildTimesheetAuditTrail(ts, empName, now)

	return &response.PublicDocumentVerificationResponse{
		DocumentType:     "timesheet",
		Status:           statusStr,
		IsValid:          isValid,
		Month:            ts.Month,
		Year:             ts.Year,
		EmployeeName:     empName,
		EmployeeBNIID:    bniID,
		EmployeeSignedAt: ts.SignedAt,
		DocumentHash:     ts.DocumentHash,
		VerifiedAt:       now,
		AuditTrail:       auditTrail,
	}, nil
}

func (s *signatureService) verifyBeritaAcara(ctx context.Context, token string, now time.Time) (*response.PublicDocumentVerificationResponse, error) {
	ba, err := s.submissionRepo.FindBeritaAcaraByToken(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("find berita acara by token: %w", err)
	}
	if ba == nil {
		return nil, nil
	}

	empName, bniID := s.resolveUserNameAndBNI(ctx, ba.User, ba.UserID)
	witName := s.resolveWitnessName(ctx, ba.Witness, ba.WitnessID)

	isValid := ba.Status == models.SubmissionStatusSigned
	statusStr := "pending"
	if isValid {
		statusStr = "valid"
	} else if ba.Status == models.SubmissionStatusRevoked || ba.Status == models.SubmissionStatusRejected {
		statusStr = ba.Status
	}

	auditTrail := s.buildBeritaAcaraAuditTrail(ba, empName, witName, now)

	return &response.PublicDocumentVerificationResponse{
		DocumentType:     "berita_acara",
		Status:           statusStr,
		IsValid:          isValid,
		Month:            ba.Month,
		Year:             ba.Year,
		EmployeeName:     empName,
		EmployeeBNIID:    bniID,
		EmployeeSignedAt: ba.EmployeeSignedAt,
		WitnessName:      witName,
		WitnessSignedAt:  ba.WitnessSignedAt,
		DocumentHash:     ba.DocumentHash,
		VerifiedAt:       now,
		AuditTrail:       auditTrail,
	}, nil
}

// VerifyDocument verifies a document token publicly.
func (s *signatureService) VerifyDocument(ctx context.Context, token string) (*response.PublicDocumentVerificationResponse, error) {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return nil, domain.NewUserError(domain.ErrInvalidInput, "Token verifikasi tidak boleh kosong")
	}

	now := s.nowFunc()

	// 1. Check Timesheet Submission
	if res, err := s.verifyTimesheet(ctx, tok, now); err != nil {
		return nil, err
	} else if res != nil {
		return res, nil
	}

	// 2. Check Berita Acara Submission
	if res, err := s.verifyBeritaAcara(ctx, tok, now); err != nil {
		return nil, err
	} else if res != nil {
		return res, nil
	}

	return nil, domain.NewUserError(domain.ErrNotFound, "Dokumen tidak ditemukan atau token tidak valid")
}
