package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/aqi/qlink-server/internal/common/constant"
	"github.com/aqi/qlink-server/internal/common/response"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/aqi/qlink-server/internal/link/model"
	linkmodel "github.com/aqi/qlink-server/internal/link/model"
	"github.com/aqi/qlink-server/internal/link/repository"
	"github.com/aqi/qlink-server/internal/link/request"
	"github.com/aqi/qlink-server/internal/link/sharding"
	"github.com/aqi/qlink-server/internal/link/vo"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

const (
	abActiveCacheTTL     = 60 * time.Second
	abActiveMissCacheTTL = 30 * time.Second
)

type abDispatchCache struct {
	Test     *model.ABTestDO         `json:"test"`
	Variants []model.ABTestVariantDO `json:"variants"`
}

type ABTestService struct {
	repo *repository.ABTestRepo
	rdb  *redis.Client
	dbs  []*gorm.DB // short_link sharded datasources for ownership checks
}

func NewABTestService(db *gorm.DB, rdb *redis.Client, dbs ...*gorm.DB) *ABTestService {
	return &ABTestService{
		repo: repository.NewABTestRepo(db, rdb),
		rdb:  rdb,
		dbs:  dbs,
	}
}

// validateShortLinkOwnership ensures req.ShortLinkCode belongs to accountNo
// before an AB test can attach to (and override) its redirect target.
func (s *ABTestService) validateShortLinkOwnership(code string, accountNo int64) error {
	if !sharding.IsValidShortLinkCode(code) {
		return errors.New("invalid short link code")
	}
	prefix, tableSuffix := sharding.RouteShortLink(code)
	idx := sharding.GetDBIndexByPrefix(prefix)
	if idx >= len(s.dbs) || s.dbs[idx] == nil {
		return errors.New("short link shard unavailable")
	}
	var link linkmodel.ShortLinkDO
	err := s.dbs[idx].Table(sharding.GetTableName("short_link", tableSuffix)).
		Where("code = ? AND account_no = ? AND del = 0", code, accountNo).First(&link).Error
	if err != nil {
		return errors.New("short link not found")
	}
	return nil
}

func (s *ABTestService) activeCacheKey(code string) string {
	return constant.RedisKey("ab:active:" + code)
}

// invalidateActiveCache drops the dispatch cache for the short link and the
// redirect cache so AB changes take effect on the very next request.
func (s *ABTestService) invalidateActiveCache(code string) {
	if code == "" {
		return
	}
	ctx := context.Background()
	if s.rdb != nil {
		s.rdb.Del(ctx, s.activeCacheKey(code))
		s.rdb.Del(ctx, constant.FormatShortLinkCacheKey(code))
	}
}

// Create creates an AB test with variants.
func (s *ABTestService) Create(req *request.CreateABTestRequest, accountNo int64) *response.JsonData {
	// P0-4: verify the target short link belongs to the current account.
	if err := s.validateShortLinkOwnership(req.ShortLinkCode, accountNo); err != nil {
		return response.BuildError(err.Error())
	}
	for _, vr := range req.Variants {
		if err := util.ValidateRedirectURL(vr.TargetURL); err != nil {
			return response.BuildError("invalid variant target url: " + err.Error())
		}
	}

	// Check no active test for this short link
	existing, _ := s.repo.FindActiveByShortLinkCode(req.ShortLinkCode, accountNo)
	if existing != nil {
		return response.BuildError("this short link already has a running AB test")
	}

	trafficSplit := req.TrafficSplit
	if trafficSplit == "" {
		trafficSplit = "equal"
	}
	if len(req.Variants) < 2 {
		return response.BuildError("at least 2 variants required")
	}
	if trafficSplit == "weighted" {
		sum := 0
		for _, vr := range req.Variants {
			if vr.Weight < 0 {
				return response.BuildError("variant weight must not be negative")
			}
			sum += vr.Weight
		}
		if sum != 100 {
			return response.BuildError("variant weights must sum to 100")
		}
	}

	abTest := &model.ABTestDO{
		AccountNo:     accountNo,
		ShortLinkCode: req.ShortLinkCode,
		GroupID:       int64(req.GroupID),
		Name:          req.Name,
		Status:        "draft",
		TrafficSplit:  trafficSplit,
		StartTime:     req.StartTime,
		EndTime:       req.EndTime,
	}
	if err := s.repo.Create(abTest); err != nil {
		return response.BuildError("create ab test failed: " + err.Error())
	}

	// Create variants
	for i, vr := range req.Variants {
		weight := vr.Weight
		if trafficSplit == "equal" {
			weight = 100 / len(req.Variants)
			if i == len(req.Variants)-1 {
				weight = 100 - (weight * (len(req.Variants) - 1))
			}
		}
		isControl := vr.IsControl
		if isControl != 1 {
			isControl = 0
		}

		variant := &model.ABTestVariantDO{
			ABTestID:    abTest.ID,
			Name:        vr.Name,
			TargetURL:   vr.TargetURL,
			Weight:      weight,
			IsControl:   isControl,
			Description: vr.Description,
			IsActive:    1,
		}
		if err := s.repo.CreateVariant(variant); err != nil {
			return response.BuildError("create variant failed: " + err.Error())
		}
	}

	s.invalidateActiveCache(req.ShortLinkCode)
	return response.BuildSuccessData(s.toVO(abTest))
}

// Get returns AB test details with variants.
// findOwned loads an AB test and verifies it belongs to accountNo so callers
// cannot read/modify other users' tests by guessing IDs.
func (s *ABTestService) findOwned(id, accountNo int64) (*model.ABTestDO, *response.JsonData) {
	t, err := s.repo.FindByID(id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, response.BuildError("AB test not found")
		}
		return nil, response.BuildError(err.Error())
	}
	if t.AccountNo != accountNo {
		// Same message as a missing record: do not leak that the ID exists.
		return nil, response.BuildError("AB test not found")
	}
	return t, nil
}

func (s *ABTestService) Get(id, accountNo int64) *response.JsonData {
	t, errResp := s.findOwned(id, accountNo)
	if errResp != nil {
		return errResp
	}
	return response.BuildSuccessData(s.toVO(t))
}

// Update updates AB test metadata.
func (s *ABTestService) Update(id int64, accountNo int64, req *request.UpdateABTestRequest) *response.JsonData {
	t, errResp := s.findOwned(id, accountNo)
	if errResp != nil {
		return errResp
	}

	if req.Name != "" {
		t.Name = req.Name
	}
	if req.Description != "" {
		t.Description = req.Description
	}
	if req.TrafficSplit != "" {
		t.TrafficSplit = req.TrafficSplit
	}
	if req.StartTime != nil {
		t.StartTime = req.StartTime
	}
	if req.EndTime != nil {
		t.EndTime = req.EndTime
	}
	if err := s.repo.Update(t); err != nil {
		return response.BuildError(err.Error())
	}
	s.invalidateActiveCache(t.ShortLinkCode)
	return response.BuildSuccessData(s.toVO(t))
}

// Start starts a draft AB test.
func (s *ABTestService) Start(id int64, accountNo int64, req *request.StartABTestRequest) *response.JsonData {
	t, errResp := s.findOwned(id, accountNo)
	if errResp != nil {
		return errResp
	}
	if t.Status != "draft" {
		return response.BuildError("only draft AB tests can be started")
	}
	if err := s.validateShortLinkOwnership(t.ShortLinkCode, t.AccountNo); err != nil {
		return response.BuildError(err.Error())
	}

	// Check at least 2 active variants
	variants, _ := s.repo.FindVariantsByABTestID(t.ID)
	if len(variants) < 2 {
		return response.BuildError("at least 2 active variants required")
	}

	t.Status = "running"
	if req.StartTime != nil {
		t.StartTime = req.StartTime
	} else {
		now := time.Now().Truncate(time.Second)
		t.StartTime = &now
	}
	if err := s.repo.Update(t); err != nil {
		return response.BuildError(err.Error())
	}
	s.invalidateActiveCache(t.ShortLinkCode)
	return response.BuildSuccessData(s.toVO(t))
}

// Stop stops a running AB test.
func (s *ABTestService) Stop(id int64, accountNo int64, req *request.StopABTestRequest) *response.JsonData {
	t, errResp := s.findOwned(id, accountNo)
	if errResp != nil {
		return errResp
	}
	if t.Status != "running" {
		return response.BuildError("only running AB tests can be stopped")
	}

	t.Status = "completed"
	if req.EndTime != nil {
		t.EndTime = req.EndTime
	} else {
		now := time.Now()
		t.EndTime = &now
	}
	if err := s.repo.Update(t); err != nil {
		return response.BuildError(err.Error())
	}
	s.invalidateActiveCache(t.ShortLinkCode)
	return response.BuildSuccessData(s.toVO(t))
}

// Delete soft-deletes an AB test. A running test must be stopped first.
func (s *ABTestService) Delete(id int64, accountNo int64) *response.JsonData {
	t, errResp := s.findOwned(id, accountNo)
	if errResp != nil {
		return errResp
	}
	if t.Status == "running" {
		return response.BuildError("stop AB test before deleting")
	}
	if err := s.repo.Delete(id); err != nil {
		return response.BuildError(err.Error())
	}
	s.invalidateActiveCache(t.ShortLinkCode)
	return response.BuildSuccess()
}

// List returns paginated AB test list.
func (s *ABTestService) List(req *request.ABTestListRequest, accountNo int64) *response.JsonData {
	page := req.Page
	if page < 1 {
		page = 1
	}
	size := req.Size
	if size < 1 || size > 100 {
		size = 10
	}

	list, total, err := s.repo.List(accountNo, page, size, req.Status, req.ShortLinkCode)
	if err != nil {
		return response.BuildError(err.Error())
	}

	vos := make([]vo.ABTestVO, 0, len(list))
	for _, t := range list {
		vos = append(vos, *s.toVO(&t))
	}

	return response.BuildSuccessData(vo.ABTestListVO{
		Total: total,
		Page:  page,
		Size:  size,
		List:  vos,
	})
}

// Statistics returns click statistics for an AB test.
func (s *ABTestService) Statistics(id int64, accountNo int64) *response.JsonData {
	t, errResp := s.findOwned(id, accountNo)
	if errResp != nil {
		return errResp
	}

	variants, _ := s.repo.FindAllVariantsByABTestID(t.ID)
	ctx := context.Background()

	vids := make([]int64, len(variants))
	for i, v := range variants {
		vids[i] = v.ID
	}
	counts, _ := s.repo.GetClickCounts(ctx, t.ID, vids)

	var totalClicks int64
	variantStats := make([]vo.ABTestVariantStatVO, 0, len(variants))
	var maxClicks int64
	var maxVariant *vo.ABTestVariantVO

	for _, v := range variants {
		c := counts[v.ID]
		totalClicks += c
		stat := vo.ABTestVariantStatVO{
			Variant: vo.ABTestVariantVO{
				ID:          v.ID,
				Name:        v.Name,
				TargetURL:   v.TargetURL,
				Weight:      v.Weight,
				IsControl:   v.IsControl,
				Description: v.Description,
				IsActive:    v.IsActive,
				GmtCreate:   v.GmtCreate,
			},
			ClickCount: c,
		}
		if c > maxClicks {
			maxClicks = c
			maxVariant = &vo.ABTestVariantVO{
				ID:          v.ID,
				Name:        v.Name,
				TargetURL:   v.TargetURL,
				Weight:      v.Weight,
				IsControl:   v.IsControl,
				Description: v.Description,
				IsActive:    v.IsActive,
				GmtCreate:   v.GmtCreate,
			}
		}
		variantStats = append(variantStats, stat)
	}

	// Calculate percentages
	for i := range variantStats {
		if totalClicks > 0 {
			variantStats[i].Percentage = float64(variantStats[i].ClickCount) / float64(totalClicks) * 100
		}
	}

	return response.BuildSuccessData(vo.ABTestStatVO{
		ABTestID:       id,
		Variants:       variantStats,
		WinningVariant: maxVariant,
	})
}

// GetVariantForDispatch resolves which variant to redirect to for the given short link.
// Returns (targetURL, variantID, true) if AB test is active for this link, or ("", 0, false) otherwise.
func (s *ABTestService) GetVariantForDispatch(ctx context.Context, shortLinkCode string, accountNo int64, userIP, userAgent string) (targetURL string, variantID int64) {
	var cached *abDispatchCache
	if s.rdb != nil {
		if raw, err := s.rdb.Get(ctx, s.activeCacheKey(shortLinkCode)).Result(); err == nil {
			if raw == "none" {
				return "", 0
			}
			var c abDispatchCache
			if json.Unmarshal([]byte(raw), &c) == nil && c.Test != nil {
				cached = &c
			}
		}
	}

	var t *model.ABTestDO
	var variants []model.ABTestVariantDO
	if cached != nil {
		t = cached.Test
		variants = cached.Variants
	} else {
		tt, err := s.repo.FindActiveByShortLinkCode(shortLinkCode, accountNo)
		if err != nil || !tt.IsRunning() {
			if s.rdb != nil {
				s.rdb.Set(ctx, s.activeCacheKey(shortLinkCode), "none", abActiveMissCacheTTL)
			}
			return "", 0
		}
		vars, err := s.repo.FindVariantsByABTestID(tt.ID)
		if err != nil || len(vars) == 0 {
			return "", 0
		}
		t = tt
		variants = vars
		if s.rdb != nil {
			if b, err := json.Marshal(abDispatchCache{Test: t, Variants: variants}); err == nil {
				s.rdb.Set(ctx, s.activeCacheKey(shortLinkCode), string(b), abActiveCacheTTL)
			}
		}
	}
	if t == nil || !t.IsRunning() || t.AccountNo != accountNo || len(variants) == 0 {
		return "", 0
	}

	// Check Redis for existing session assignment
	sessionID := repository.SessionID(userIP, userAgent, t.ID)
	assignedID, err := s.repo.GetAssignedVariant(ctx, sessionID)
	if err == nil && assignedID > 0 {
		// Verify the assigned variant is still active
		for _, v := range variants {
			if v.ID == assignedID {
				// Record click
				_ = s.repo.IncrementClickCount(ctx, t.ID, v.ID)
				return v.TargetURL, v.ID
			}
		}
	}

	// Select new variant
	selected := s.repo.SelectVariant(variants, sessionID, t.TrafficSplit)
	if selected.ID == 0 {
		return "", 0
	}

	// Persist session assignment
	_ = s.repo.AssignVariant(ctx, sessionID, selected.ID)
	_ = s.repo.IncrementClickCount(ctx, t.ID, selected.ID)

	return selected.TargetURL, selected.ID
}

func (s *ABTestService) toVO(t *model.ABTestDO) *vo.ABTestVO {
	vars, _ := s.repo.FindAllVariantsByABTestID(t.ID)
	variantVOs := make([]vo.ABTestVariantVO, 0, len(vars))
	for _, v := range vars {
		variantVOs = append(variantVOs, vo.ABTestVariantVO{
			ID:          v.ID,
			Name:        v.Name,
			TargetURL:   v.TargetURL,
			Weight:      v.Weight,
			IsControl:   v.IsControl,
			Description: v.Description,
			IsActive:    v.IsActive,
			GmtCreate:   v.GmtCreate,
		})
	}
	return &vo.ABTestVO{
		ID:            t.ID,
		AccountNo:     t.AccountNo,
		ShortLinkCode: t.ShortLinkCode,
		GroupID:       t.GroupID,
		Name:          t.Name,
		Description:   t.Description,
		Status:        t.Status,
		TrafficSplit:  t.TrafficSplit,
		StartTime:     t.StartTime,
		EndTime:       t.EndTime,
		Variants:      variantVOs,
		GmtCreate:     t.GmtCreate,
	}
}
