package main

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/laoin114514/jmapi"
)

type searchEntry struct {
	items []jmapi.AlbumListItem
	total int
	at    time.Time
}

// SearchCache 缓存「上游 API 的一页」（80 条）。
//
// 为什么要缓存上游页而不是显示页：显示页是按 6 条切出来的，翻 6 页才往前
// 挪一个上游页；不缓存的话每翻一页都要重新请求一次源站。
type SearchCache struct {
	mu sync.Mutex
	m  map[string]*searchEntry
}

const (
	searchTTL      = 10 * time.Minute
	searchCacheMax = 64
)

func NewSearchCache() *SearchCache {
	return &SearchCache{m: make(map[string]*searchEntry)}
}

func (c *SearchCache) get(key string) (*searchEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || time.Since(e.at) > searchTTL {
		return nil, false
	}
	return e, true
}

func (c *SearchCache) put(key string, e *searchEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= searchCacheMax {
		// 简单粗暴：满了就清空。搜索缓存丢了最多多一次网络往返，
		// 不值得为它写一套 LRU。
		c.m = make(map[string]*searchEntry)
	}
	c.m[key] = e
}

// apiPage 取上游第 page 页（1 基，每页 80 条）。
func (s *Server) apiPage(keyword, order string, page int) ([]jmapi.AlbumListItem, int, error) {
	key := keyword + "\x00" + order + "\x00" + strconv.Itoa(page)
	if e, ok := s.search.get(key); ok {
		return e.items, e.total, nil
	}

	jc, err := s.upstream()
	if err != nil {
		return nil, 0, err
	}
	s.jmu.Lock()
	res, err := jc.Search(keyword, page, 0, order, "", "", "")
	s.jmu.Unlock()
	if err != nil {
		return nil, 0, err
	}
	e := &searchEntry{items: res.Items, total: res.Total, at: time.Now()}
	s.search.put(key, e)
	return e.items, e.total, nil
}

// sliceFrom 把上游 80 条/页切成客户端要的 6 条/页（搜索和发现页共用）。
//
// fetch(apiPage) 取上游第 apiPage 页（1 基）。
//   - 显示页越界 → 收敛到最后一页重取；
//   - 正好跨在 80 条边界上 → 补取下一条上游页。
//
// 返回 (本页条目, 实际页号, 总页数, 总条数)。总页数 0 表示上游没给总数。
func (s *Server) sliceFrom(fetch func(apiPage int) ([]jmapi.AlbumListItem, int, error), page int) ([]jmapi.AlbumListItem, int, int, int, error) {
	if page < 1 {
		page = 1
	}
	locate := func(p int) (start, apiPage, offset int) {
		start = (p - 1) * perPage
		return start, start/apiPageSize + 1, start % apiPageSize
	}

	_, apiIdx, offset := locate(page)
	items, total, err := fetch(apiIdx)
	if err != nil {
		return nil, page, 0, 0, err
	}

	lastDisplay := 0
	if total > 0 {
		lastDisplay = (total + perPage - 1) / perPage
		if lastDisplay < 1 {
			lastDisplay = 1
		}
		if page > lastDisplay {
			page = lastDisplay
			_, apiIdx, offset = locate(page)
			items, total, err = fetch(apiIdx)
			if err != nil {
				return nil, page, 0, 0, err
			}
		}
	}

	end := offset + perPage
	if end > len(items) {
		end = len(items)
	}
	pageItems := append([]jmapi.AlbumListItem{}, items[offset:end]...)

	// 跨上游页边界：补取下一条上游页
	if len(pageItems) < perPage && len(items) >= apiPageSize {
		more, _, err := fetch(apiIdx + 1)
		if err != nil {
			return nil, page, 0, 0, fmt.Errorf("补取下一页失败：%w", err)
		}
		need := perPage - len(pageItems)
		if need > len(more) {
			need = len(more)
		}
		pageItems = append(pageItems, more[:need]...)
	}

	return pageItems, page, lastDisplay, total, nil
}

// searchSlice 关键词搜索：把上游 80/页切成 6/页。
func (s *Server) searchSlice(keyword, order string, page int) ([]jmapi.AlbumListItem, int, int, int, error) {
	return s.sliceFrom(func(apiPage int) ([]jmapi.AlbumListItem, int, error) {
		return s.apiPage(keyword, order, apiPage)
	}, page)
}

// discoverSlice 发现页（周/月热门 + 分类 / 主题）：同样切成 6/页。
// timeRange 是 "w"（周）或 "m"（月），category 是分类值（"0" = 全部），
// theme 是主题词（空 = 不按主题过滤）。
func (s *Server) discoverSlice(timeRange, category, theme string, page int) ([]jmapi.AlbumListItem, int, int, int, error) {
	return s.sliceFrom(func(apiPage int) ([]jmapi.AlbumListItem, int, error) {
		return s.discoverAPIPage(timeRange, category, theme, apiPage)
	}, page)
}

// discoverAPIPage 取上游一页「发现」结果（按观看数 + 时间窗），带缓存。
//
// 两条路：
//   - 没有主题 → CategoriesFilter（分类筛选 + 周/月 + 按观看），即「本周/本月热门」；
//   - 有主题   → Search（`+主题` + 周/月 + 按观看）。主题是搜索词不是分类，
//     上游的分类接口不认它（`sub_category` 移动端 API 直接被忽略）。
//
// 复用 searchEntry + SearchCache，key 前缀用 disc 区分。
func (s *Server) discoverAPIPage(timeRange, category, theme string, page int) ([]jmapi.AlbumListItem, int, error) {
	key := "disc\x00" + timeRange + "\x00" + category + "\x00" + theme + "\x00" + strconv.Itoa(page)
	if e, ok := s.discover.get(key); ok {
		return e.items, e.total, nil
	}
	jc, err := s.upstream()
	if err != nil {
		return nil, 0, err
	}
	var res *jmapi.SearchResult
	if theme != "" {
		// 主题词一律按「包含」拼（`+词`），和网站点主题的行为一致。
		query := theme
		if !strings.HasPrefix(query, "+") && !strings.HasPrefix(query, "-") {
			query = "+" + query
		}
		// ⚠️ 实测（2026-11-29）：上游 `/search` 的 `t` 参数**被忽略** ——
		//    `o=mv` + `t=w/m/a` 三种都返回同样的 8124 条。时间窗必须拼进 `o`
		//    （`mv_w` = 21 条、`mv_m` = 130 条），和 `CategoriesFilter` 的做法一致。
		order := jmapi.OrderByView
		if timeRange == "w" || timeRange == "m" {
			order += "_" + timeRange
		}
		s.jmu.Lock()
		res, err = jc.Search(query, page, 0, order, "", "", "")
		s.jmu.Unlock()
	} else {
		s.jmu.Lock()
		res, err = jc.CategoriesFilter(page, timeRange, category, jmapi.OrderByView, "")
		s.jmu.Unlock()
	}
	if err != nil {
		return nil, 0, err
	}
	e := &searchEntry{items: res.Items, total: res.Total, at: time.Now()}
	s.discover.put(key, e)
	return e.items, e.total, nil
}
