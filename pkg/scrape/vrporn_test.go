package scrape

import (
	"net/url"
	"strconv"
	"testing"
)

func TestVRPornStudioURL(t *testing.T) {
	for _, page := range []int{1, 2} {
		u, err := url.Parse(vrPornStudioURL("https://vrporn.com/studio/example/", page))
		if err != nil {
			t.Fatal(err)
		}
		if u.Path != "/proxy/api/content/v1/videos/studio/example" {
			t.Errorf("unexpected studio path: %s", u.Path)
		}
		q := u.Query()
		if q.Get("page") != strconv.Itoa(page) || q.Get("is-ar") != "true" || q.Get("is-toys") != "true" {
			t.Errorf("page %d: expected both AR and toy scenes, got %s", page, u.RawQuery)
		}
	}
}
