package request

// ShortLinkUpdateRequest is the request body for updating a short link.
type ShortLinkUpdateRequest struct {
	ID            FlexInt64 `json:"mappingId"`
	GroupID       FlexInt64 `json:"groupId"`
	Title         string    `json:"title"`
	OriginalUrl   string    `json:"originalUrl"`
	Domain        string    `json:"domain"`
	DomainType    string    `json:"domainType"`
	DomainId      FlexInt64 `json:"domainId"`
	Code          string    `json:"code"`
	Password      string    `json:"password"`
	PasswordHint  string    `json:"passwordHint"`
	Expired       string    `json:"expired"`
	ClearPassword bool      `json:"clearPassword"`
	ClearExpired  bool      `json:"clearExpired"`
	ClearDomain   bool      `json:"clearDomain"`
}
