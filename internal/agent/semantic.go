package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ShortLinkSemantic stores agent-facing semantic metadata for a short link.
// It lives in aqicloud_link_0 so no ALTER is required on hot sharded tables.
type ShortLinkSemantic struct {
	ID              uint64    `gorm:"column:id;primaryKey;autoIncrement" json:"-"`
	AccountNo       int64     `gorm:"column:account_no;uniqueIndex:uk_account_code" json:"account_no"`
	Code            string    `gorm:"column:code;size:16;uniqueIndex:uk_account_code" json:"code"`
	Title           string    `gorm:"column:title;size:255" json:"title"`
	TagsJSON        string    `gorm:"column:tags_json;type:text" json:"-"`
	Campaign        string    `gorm:"column:campaign;size:128" json:"campaign"`
	Audience        string    `gorm:"column:audience;size:128" json:"audience"`
	TargetSignature string    `gorm:"column:target_signature;size:64" json:"target_signature"`
	IntentText      string    `gorm:"column:intent_text;type:text" json:"-"`
	Status          string    `gorm:"column:status;size:16" json:"status"`
	GmtCreate       time.Time `gorm:"column:gmt_create;autoCreateTime" json:"gmt_create"`
	GmtModified     time.Time `gorm:"column:gmt_modified;autoUpdateTime" json:"gmt_modified"`
}

// semanticTable is fully qualified for MySQL (DSN has no default database);
// unit tests override it to an unqualified name for in-memory SQLite.
var semanticTable = "aqicloud_link_0.short_link_semantic"

func (ShortLinkSemantic) TableName() string { return semanticTable }

// SemanticInput is the controlled metadata an Agent may attach to a link.
type SemanticInput struct {
	Title           string   `json:"title"`
	Tags            []string `json:"tags"`
	Campaign        string   `json:"campaign"`
	Audience        string   `json:"audience"`
	TargetSignature string   `json:"targetSignature"`
}

// TargetSignature computes a stable SHA-256 over the normalized target URL,
// so Agents can dedupe or recognize semantically identical destinations.
func TargetSignature(rawURL string) string {
	s := strings.TrimSpace(strings.ToLower(rawURL))
	s = strings.TrimSuffix(s, "/")
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func normalizeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := map[string]bool{}
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" || len(t) > 32 || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if len(out) >= 16 {
			break
		}
	}
	return out
}

func (in SemanticInput) normalized(originalURL string) (ShortLinkSemantic, error) {
	tags, err := json.Marshal(normalizeTags(in.Tags))
	if err != nil {
		return ShortLinkSemantic{}, err
	}
	sig := strings.TrimSpace(in.TargetSignature)
	if len(sig) != 64 {
		sig = TargetSignature(originalURL)
	}
	title := strings.TrimSpace(in.Title)
	if len(title) > 255 {
		title = title[:255]
	}
	campaign := strings.TrimSpace(in.Campaign)
	if len(campaign) > 128 {
		campaign = campaign[:128]
	}
	audience := strings.TrimSpace(in.Audience)
	if len(audience) > 128 {
		audience = audience[:128]
	}
	intent := strings.Join([]string{title, string(tags), campaign, audience}, " ")
	return ShortLinkSemantic{
		Title:           title,
		TagsJSON:        string(tags),
		Campaign:        campaign,
		Audience:        audience,
		TargetSignature: sig,
		IntentText:      intent,
		Status:          "ACTIVE",
	}, nil
}

func UpsertSemantic(db *gorm.DB, accountNo int64, code, originalURL string, in SemanticInput) error {
	row, err := in.normalized(originalURL)
	if err != nil {
		return err
	}
	row.AccountNo = accountNo
	row.Code = code
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "account_no"}, {Name: "code"}},
		UpdateAll: true,
	}).Create(&row).Error
}

func SetSemanticStatus(db *gorm.DB, accountNo int64, code, status string) error {
	return db.Model(&ShortLinkSemantic{}).
		Where("account_no = ? AND code = ?", accountNo, code).
		Update("status", status).Error
}

type SemanticMatch struct {
	Code            string   `json:"code"`
	Title           string   `json:"title"`
	Tags            []string `json:"tags"`
	Campaign        string   `json:"campaign"`
	Audience        string   `json:"audience"`
	TargetSignature string   `json:"targetSignature"`
	Status          string   `json:"status"`
	Score           int      `json:"score"`
}

type SemanticQuery struct {
	Intent          string   `json:"intent"`
	Tags            []string `json:"tags"`
	Campaign        string   `json:"campaign"`
	Audience        string   `json:"audience"`
	TargetSignature string   `json:"targetSignature"`
	Limit           int      `json:"limit"`
}

// SearchSemantic ranks owned links by controlled intent tokens (rule-based, mode:"rule").
// Account filter is mandatory: a token can never discover another tenant's links.
func SearchSemantic(db *gorm.DB, accountNo int64, q SemanticQuery) ([]SemanticMatch, error) {
	limit := q.Limit
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	var rows []ShortLinkSemantic
	tx := db.Where("account_no = ?", accountNo)
	if q.Campaign != "" {
		tx = tx.Where("campaign = ?", strings.TrimSpace(q.Campaign))
	}
	if q.Audience != "" {
		tx = tx.Where("audience = ?", strings.TrimSpace(q.Audience))
	}
	if q.TargetSignature != "" {
		tx = tx.Where("target_signature = ?", strings.TrimSpace(q.TargetSignature))
	}
	if err := tx.Limit(500).Find(&rows).Error; err != nil {
		return nil, err
	}
	intentTokens := tokens(q.Intent)
	wantTags := normalizeTags(q.Tags)
	matches := make([]SemanticMatch, 0, len(rows))
	for _, r := range rows {
		var tags []string
		_ = json.Unmarshal([]byte(r.TagsJSON), &tags)
		score := 0
		if q.Intent == "" && len(wantTags) == 0 {
			score = 1 // pure filter match
		}
		hay := tokens(r.Title + " " + r.Campaign + " " + r.Audience + " " + strings.Join(tags, " "))
		for tok := range intentTokens {
			if hay[tok] {
				score += 3
			}
		}
		for _, want := range wantTags {
			for _, got := range tags {
				if strings.EqualFold(want, got) {
					score += 4
					break
				}
			}
		}
		if q.Campaign != "" && strings.EqualFold(r.Campaign, strings.TrimSpace(q.Campaign)) {
			score += 2
		}
		if score > 0 {
			matches = append(matches, SemanticMatch{
				Code: r.Code, Title: r.Title, Tags: tags, Campaign: r.Campaign,
				Audience: r.Audience, TargetSignature: r.TargetSignature,
				Status: r.Status, Score: score,
			})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		return matches[i].Code < matches[j].Code
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}

func tokens(s string) map[string]bool {
	out := map[string]bool{}
	for _, part := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r >= '一' && r <= '鿿')
	}) {
		if len(part) >= 2 {
			out[part] = true
		}
		// also emit 2-gram slices for Chinese phrases
		runes := []rune(part)
		for i := 0; i+1 < len(runes); i++ {
			out[string(runes[i:i+2])] = true
		}
	}
	return out
}
