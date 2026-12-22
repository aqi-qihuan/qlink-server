package request

// ShortLinkDelRequest is the request body for deleting a short link.
type ShortLinkDelRequest struct {
	GroupID   FlexInt64 `json:"groupId"`
	MappingID FlexInt64 `json:"mappingId"`
	Code      string    `json:"code"`
}
