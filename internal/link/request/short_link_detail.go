package request

// ShortLinkDetailRequest is the request body for getting short link detail.
type ShortLinkDetailRequest struct {
	GroupID   FlexInt64 `json:"groupId"`
	MappingID FlexInt64 `json:"mappingId"`
}
