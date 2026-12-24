package relaygauge

import (
	"math"
	"net/url"
	"strconv"
)

const defaultListPageSize = 10

func parseListPage(query url.Values) (page, pageSize, offset int, err error) {
	page, pageSize = 1, defaultListPageSize
	if raw := query.Get("page"); raw != "" {
		page, err = strconv.Atoi(raw)
		if err != nil || page < 1 {
			return 0, 0, 0, validationError("页码必须是正整数。")
		}
	}
	if raw := query.Get("page_size"); raw != "" {
		pageSize, err = strconv.Atoi(raw)
		if err != nil || pageSize < 1 || pageSize > 200 {
			return 0, 0, 0, validationError("每页数量必须在 1 到 200 之间。")
		}
	}
	if page-1 > math.MaxInt/pageSize {
		return 0, 0, 0, validationError("页码超出可查询范围。")
	}
	return page, pageSize, (page - 1) * pageSize, nil
}
