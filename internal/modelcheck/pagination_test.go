package modelcheck

import (
	"net/url"
	"testing"
)

func TestParseListPage(t *testing.T) {
	for _, example := range []struct {
		query string
		page  int
		size  int
		off   int
		bad   bool
	}{
		{"", 1, 10, 0, false},
		{"page=3", 3, 10, 20, false},
		{"page=2&page_size=25", 2, 25, 25, false},
		{"page=4&page_size=200", 4, 200, 600, false},
		{"page=0", 0, 0, 0, true},
		{"page=-1", 0, 0, 0, true},
		{"page_size=201", 0, 0, 0, true},
		{"page_size=nope", 0, 0, 0, true},
	} {
		t.Run(example.query, func(t *testing.T) {
			page, size, offset, err := parseListPage(mustQuery(example.query))
			if example.bad {
				if err == nil {
					t.Fatalf("parseListPage(%q) unexpectedly succeeded", example.query)
				}
				return
			}
			if err != nil || page != example.page || size != example.size || offset != example.off {
				t.Fatalf("parseListPage(%q) = (%d, %d, %d, %v)", example.query, page, size, offset, err)
			}
		})
	}
}

func mustQuery(raw string) url.Values {
	query, err := url.ParseQuery(raw)
	if err != nil {
		panic(err)
	}
	return query
}
