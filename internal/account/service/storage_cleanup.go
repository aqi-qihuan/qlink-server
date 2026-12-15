package service

import (
	"context"
	"log"
	"time"

	accountmodel "github.com/aqi/qlink-server/internal/account/model"
	"github.com/aqi/qlink-server/internal/common/storage"
	"gorm.io/gorm"
)

// StorageCleanupService removes orphaned avatar objects from RustFS: objects
// under user/ that are no longer referenced by any account's head_img and are
// older than maxAge. This covers "upload then abandon registration" and other
// cases where the DB update never happened.
type StorageCleanupService struct {
	db      *gorm.DB
	storage storage.Storage
	maxAge  time.Duration
}

func NewStorageCleanupService(db *gorm.DB, store storage.Storage, maxAge time.Duration) *StorageCleanupService {
	return &StorageCleanupService{db: db, storage: store, maxAge: maxAge}
}

// CleanupOrphans runs one cleanup pass. Safe to call repeatedly.
func (s *StorageCleanupService) CleanupOrphans() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Collect all head_img values currently referenced in the DB.
	var headImgs []string
	if err := s.db.WithContext(ctx).Model(&accountmodel.AccountDO{}).
		Where("head_img IS NOT NULL AND head_img <> ''").
		Pluck("head_img", &headImgs).Error; err != nil {
		log.Printf("[StorageCleanup] query head_img failed: %v", err)
		return
	}
	referenced := make(map[string]struct{}, len(headImgs))
	for _, u := range headImgs {
		if key := storage.ObjectKeyFromURL(u); key != "" {
			referenced[key] = struct{}{}
		}
	}

	objects, err := s.storage.ListObjects("user/")
	if err != nil {
		log.Printf("[StorageCleanup] list objects failed: %v", err)
		return
	}

	cutoff := time.Now().Add(-s.maxAge)
	deleted, skipped := 0, 0
	for _, obj := range objects {
		if obj.Key == "" || obj.LastModified.IsZero() {
			skipped++ // conservative: never delete objects with unknown age
			continue
		}
		if _, ok := referenced[obj.Key]; ok {
			continue
		}
		if obj.LastModified.After(cutoff) {
			continue // too recent, may be an in-flight upload
		}
		if err := s.storage.Delete(obj.Key); err != nil {
			log.Printf("[StorageCleanup] delete %s failed: %v", obj.Key, err)
			continue
		}
		deleted++
	}
	log.Printf("[StorageCleanup] scanned=%d referenced=%d deleted=%d skipped=%d",
		len(objects), len(referenced), deleted, skipped)
}
