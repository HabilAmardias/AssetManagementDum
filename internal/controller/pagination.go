package controller

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"assetregister/internal/view"
)

const (
	listSize    = 50
	previewSize = 5
	maxPage     = 100001
)

func pageNumber(q url.Values, key string) int {
	return int(min(max(intValue(q.Get(key)), 1), maxPage))
}

func listURL(r *http.Request, key, value string) string {
	q := r.URL.Query()
	q.Del("saved")
	q.Set(key, value)
	return r.URL.Path + "?" + q.Encode()
}

// paginate consumes one lookahead row so a full last page has no Next link.
func paginate[T any](r *http.Request, key, label string, size int, items []T) ([]T, view.Pagination) {
	number := pageNumber(r.URL.Query(), key)
	pager := view.Pagination{Label: label, Number: number}
	if number > 1 {
		pager.Previous = listURL(r, key, strconv.Itoa(number-1))
		if number > 2 {
			pager.First = listURL(r, key, "1")
		}
	}
	if len(items) > size && number < maxPage {
		pager.Next = listURL(r, key, strconv.Itoa(number+1))
	}
	return items[:min(len(items), size)], pager
}

func writePageLinks(w http.ResponseWriter, r *http.Request, pager view.Pagination) {
	if !api(r) {
		return
	}
	var links []string
	for _, link := range []struct{ url, rel string }{
		{pager.First, "first"}, {pager.Previous, "prev"}, {pager.Next, "next"},
	} {
		if link.url != "" {
			links = append(links, fmt.Sprintf("<%s>; rel=%q", link.url, link.rel))
		}
	}
	if len(links) > 0 {
		w.Header().Set("Link", strings.Join(links, ", "))
	}
}
