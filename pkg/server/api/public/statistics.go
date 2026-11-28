package public

import (
	"github.com/digitalwayhk/core/pkg/server/api"
	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/digitalwayhk/core/pkg/server/types"
)

type StatisticsResponse struct{}

type Statistics struct {
	api.ServerArgs
	FilterTypes []types.ApiType  `json:"filter_types"`
	SortBy      router.SortField `json:"sort_by"`
	Order       router.SortOrder `json:"order"`
}

func (own *Statistics) Parse(req types.IRequest) error {
	return req.Bind(own)
}

func (own *Statistics) Validation(req types.IRequest) error {
	return own.ServerArgs.Validation(req)
}

func (own *Statistics) Do(req types.IRequest) (interface{}, error) {
	return make([]*router.AggregatedStats, 0), nil
}

func (own *Statistics) RouterInfo() *types.RouterInfo {
	info := api.ServerRouterInfo(own)
	return info
}
