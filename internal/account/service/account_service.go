package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/GehirnInc/crypt"
	_ "github.com/GehirnInc/crypt/md5_crypt"
	accountmodel "github.com/aqi/qlink-server/internal/account/model"
	"github.com/aqi/qlink-server/internal/account/request"
	"github.com/aqi/qlink-server/internal/common/constant"
	"github.com/aqi/qlink-server/internal/common/enums"
	"github.com/aqi/qlink-server/internal/common/model"
	"github.com/aqi/qlink-server/internal/common/mq"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

const accountCacheTTL = 30 * time.Second

type AccountService struct {
	db    *gorm.DB
	rdb   *redis.Client
	rmq   *mq.RabbitMQ
	notif *NotifyService
}

func NewAccountService(db *gorm.DB, rdb *redis.Client, rmq *mq.RabbitMQ, notif *NotifyService) *AccountService {
	return &AccountService{db: db, rdb: rdb, rmq: rmq, notif: notif}
}

// Register creates a new account and sends free traffic init event.
func (s *AccountService) Register(ctx context.Context, req *request.AccountRegisterRequest) error {
	// Validate SMS code
	if !s.notif.CheckCode(ctx, SendCodeTypeRegister, req.Phone, req.Code) {
		return fmt.Errorf("verification code is incorrect or expired")
	}

	// Check if phone already registered
	var existing accountmodel.AccountDO
	err := s.db.Where("phone = ?", req.Phone).First(&existing).Error
	if err == nil {
		return fmt.Errorf("phone number already registered")
	}
	// Distinguish "not found" (expected) from DB connection errors.
	// Without this, a DB outage during registration could create duplicate accounts.
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("check phone failed: %w", err)
	}

	// Generate account number
	accountNo := int64(util.GenerateSnowflakeID())

	// Generate password hash (bcrypt). Secret keeps a random value for
	// backward compatibility with the legacy md5-crypt schema.
	salt := "$1$" + util.GetStringNumRandom(8)
	pwdHash, err := bcrypt.GenerateFromPassword([]byte(req.Pwd), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password failed: %w", err)
	}

	account := accountmodel.AccountDO{
		AccountNo: accountNo,
		HeadImg:   req.HeadImg,
		Phone:     req.Phone,
		Pwd:       string(pwdHash),
		Secret:    salt,
		Mail:      req.Mail,
		Username:  req.Username,
		Auth:      string(enums.AUTH_DEFAULT),
	}

	if err := s.db.Create(&account).Error; err != nil {
		return fmt.Errorf("create account failed: %w", err)
	}

	// Send TRAFFIC_FREE_INIT event to MQ
	if s.rmq != nil {
		eventMsg := model.EventMessage{
			MessageId:        util.GenerateUUID(),
			EventMessageType: string(enums.TRAFFIC_FREE_INIT),
			BizId:            "1", // free product ID
			AccountNo:        accountNo,
		}
		if err := s.rmq.PublishJSON("traffic.event.exchange", "traffic.free_init.routing.key", eventMsg); err != nil {
			log.Printf("[MQ] publish TRAFFIC_FREE_INIT error: %v", err)
		}
	}

	return nil
}

// Login authenticates a user and returns a JWT token.
// Supports bcrypt (new) and legacy md5-crypt hashes (transparently upgraded
// to bcrypt on successful login). Failed attempts are counted per phone to
// slow down brute-force attacks.
func (s *AccountService) Login(req *request.AccountLoginRequest) (string, error) {
	failKey := constant.RedisKey("login:fail:" + req.Phone)
	if s.rdb != nil {
		if n, err := s.rdb.Get(context.Background(), failKey).Int(); err == nil && n >= 5 {
			return "", fmt.Errorf("too many failed attempts, please try again later")
		}
	}

	var account accountmodel.AccountDO
	if err := s.db.Where("phone = ?", req.Phone).First(&account).Error; err != nil {
		s.recordLoginFailure(failKey)
		return "", fmt.Errorf("account not found")
	}

	pwdOK := false
	if strings.HasPrefix(account.Pwd, "$2") {
		pwdOK = bcrypt.CompareHashAndPassword([]byte(account.Pwd), []byte(req.Pwd)) == nil
	} else {
		// Legacy md5-crypt hash: verify then transparently upgrade to bcrypt.
		pwdHash, err := md5CryptHash(req.Pwd, account.Secret)
		if err == nil && pwdHash == account.Pwd {
			pwdOK = true
			if newHash, err := bcrypt.GenerateFromPassword([]byte(req.Pwd), bcrypt.DefaultCost); err == nil {
				if err := s.db.Model(&accountmodel.AccountDO{}).Where("id = ?", account.ID).Update("pwd", string(newHash)).Error; err != nil {
					log.Printf("[Login] upgrade password hash failed for account %d: %v", account.AccountNo, err)
				}
			}
		}
	}
	if !pwdOK {
		s.recordLoginFailure(failKey)
		return "", fmt.Errorf("incorrect password")
	}
	if s.rdb != nil {
		s.rdb.Del(context.Background(), failKey)
	}

	// Build LoginUser and generate JWT token
	loginUser := &model.LoginUser{
		AccountNo: account.AccountNo,
		HeadImg:   account.HeadImg,
		Username:  account.Username,
		Mail:      account.Mail,
		Phone:     account.Phone,
		Auth:      account.Auth,
	}
	token, err := util.GenerateToken(loginUser)
	if err != nil {
		return "", fmt.Errorf("generate token failed: %w", err)
	}

	return token, nil
}

func (s *AccountService) recordLoginFailure(key string) {
	if s.rdb == nil {
		return
	}
	ctx := context.Background()
	if err := s.rdb.Incr(ctx, key).Err(); err == nil {
		s.rdb.Expire(ctx, key, 15*time.Minute)
	}
}

// Detail returns account info by account number. Uses Redis cache (30s TTL).
func (s *AccountService) Detail(ctx context.Context, accountNo int64) (*accountmodel.AccountDO, error) {
	cacheKey := constant.RedisKey(fmt.Sprintf("account:detail:%d", accountNo))

	// Try cache first
	if s.rdb != nil {
		cached, err := s.rdb.Get(ctx, cacheKey).Result()
		if err == nil && cached != "" {
			var account accountmodel.AccountDO
			if json.Unmarshal([]byte(cached), &account) == nil {
				return &account, nil
			}
		}
	}

	// Query DB
	var account accountmodel.AccountDO
	if err := s.db.Where("account_no = ?", accountNo).First(&account).Error; err != nil {
		return nil, fmt.Errorf("account not found")
	}

	// Cache result
	if s.rdb != nil {
		if data, err := json.Marshal(account); err == nil {
			s.rdb.Set(ctx, cacheKey, string(data), accountCacheTTL)
		}
	}

	return &account, nil
}

// Update partially updates account fields (head_img, username, mail).
// Only non-empty fields in the request are applied.
// Update applies non-empty fields and returns the previous head_img so the
// caller can clean up the replaced avatar object in storage.
func (s *AccountService) Update(ctx context.Context, accountNo int64, req *request.AccountUpdateRequest) (string, error) {
	var old accountmodel.AccountDO
	if err := s.db.Where("account_no = ?", accountNo).First(&old).Error; err != nil {
		return "", fmt.Errorf("account not found")
	}
	oldHeadImg := old.HeadImg

	updates := map[string]any{}
	if req.HeadImg != "" {
		// Validate avatar URL before persisting. A previous frontend bug wrote the
		// literal string "[object Object]" into head_img; reject anything that is
		// not a well-formed absolute http(s) URL.
		if len(req.HeadImg) > 2048 {
			return "", fmt.Errorf("invalid head_img: too long")
		}
		u, err := url.Parse(req.HeadImg)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", fmt.Errorf("invalid head_img: must be an http(s) URL")
		}
		updates["head_img"] = req.HeadImg
	}
	if req.Username != "" {
		updates["username"] = req.Username
	}
	if req.Mail != "" {
		updates["mail"] = req.Mail
	}
	if len(updates) == 0 {
		return "", nil
	}

	result := s.db.Model(&accountmodel.AccountDO{}).
		Where("account_no = ?", accountNo).
		Updates(updates)
	if result.Error != nil {
		return "", fmt.Errorf("update account failed: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return "", fmt.Errorf("account not found")
	}

	// Invalidate detail cache after successful update
	if s.rdb != nil {
		cacheKey := constant.RedisKey(fmt.Sprintf("account:detail:%d", accountNo))
		s.rdb.Del(ctx, cacheKey)
	}

	return oldHeadImg, nil
}

// md5CryptHash encrypts a password with the given salt using MD5-crypt ($1$).
// Compatible with Java's Md5Crypt.md5Crypt(password, salt).
// Returns an error if hashing fails — the caller MUST handle it, otherwise
// an empty hash could allow "" == "" authentication bypass.
func md5CryptHash(password, salt string) (string, error) {
	// md5-crypt salt MUST be a valid "$1$<salt>$" token. An empty or
	// non-prefixed salt makes the underlying crypt library auto-generate a
	// random salt, producing a non-deterministic hash that can never verify
	// at login (and historically returned "" → auth bypass). Reject it up front.
	if !strings.HasPrefix(salt, "$1$") {
		return "", fmt.Errorf("md5crypt: invalid salt %q (must start with $1$)", salt)
	}
	if body := strings.TrimSuffix(strings.TrimPrefix(salt, "$1$"), "$"); body == "" {
		return "", fmt.Errorf("md5crypt: empty salt body in %q", salt)
	}
	c := crypt.New(crypt.MD5)
	hash, err := c.Generate([]byte(password), []byte(salt))
	if err != nil {
		return "", fmt.Errorf("md5crypt failed: %w", err)
	}
	return hash, nil
}
