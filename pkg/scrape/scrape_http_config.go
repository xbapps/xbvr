package scrape

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/go-resty/resty/v2"
	"github.com/gocolly/colly/v2"
	"github.com/xbapps/xbvr/pkg/models"
)

type ScrapeHttpKeyValue struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}
type ScrapeHttpCookieDetail struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
	Path   string `json:"path"`
	Host   string `json:"host"`
}
type ScrapeHttpConfig struct {
	Headers []ScrapeHttpKeyValue     `json:"headers"`
	Cookies []ScrapeHttpCookieDetail `json:"cookies"`
	Body    string                   `json:"body"`
	Other   []ScrapeHttpKeyValue     `json:"other"`
}

type ScrapeHttpKeyAndConfig struct {
	Id     string           `json:"domain_key"`
	Config ScrapeHttpConfig `json:"config"`
}

func SetupHtmlRequest(kvKey string, req *http.Request) *http.Request {
	conf := GetScrapeHttpConfig(kvKey)
	for _, header := range conf.Headers {
		req.Header.Add(header.Key, header.Value)
	}
	for _, cookie := range conf.Cookies {
		req.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value, Domain: cookie.Domain, Path: cookie.Path})
	}
	if conf.Body != "" {
		body := strings.NewReader(conf.Body)
		req.Body = io.NopCloser(body)
	}
	return req
}
func SetupRestyRequest(kvKey string, req *resty.Request) *resty.Request {
	conf := GetScrapeHttpConfig(kvKey)
	for _, header := range conf.Headers {
		req.SetHeader(header.Key, header.Value)
	}
	for _, cookie := range conf.Cookies {
		req.SetCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value, Domain: cookie.Domain, Path: cookie.Path})
	}
	if conf.Body != "" {
		body := strings.NewReader(conf.Body)
		req.Body = io.NopCloser(body)
	}
	return req
}
func SetupCollector(kvKey string, collector *colly.Collector) *colly.Collector {
	conf := GetScrapeHttpConfig(kvKey)
	// setup header for the OnRequest Function
	if len(conf.Headers) > 0 || conf.Body != "" {
		collector.OnRequest(func(r *colly.Request) {
			for _, header := range conf.Headers {
				r.Headers.Set(header.Key, header.Value)
			}
			if conf.Body != "" {
				body := strings.NewReader(conf.Body)
				r.Body = io.NopCloser(body)
			}
		})
	}
	// setup cookies
	for _, cookie := range conf.Cookies {
		// The cookie jar matches on the URL host, so the host must be passed
		// as a full URL. A bare host ("www.example.com") has no scheme, so
		// url.Parse() treats it as a path with an empty host and the cookie
		// is silently stored under an empty key that never matches a real
		// request. Prepend the scheme when none is present.
		cookieURL := cookie.Host
		if !strings.Contains(cookieURL, "://") {
			cookieURL = "https://" + cookieURL
		}
		c := collector.Cookies(cookieURL)
		newcookie := http.Cookie{Name: cookie.Name, Value: cookie.Value, Domain: cookie.Domain, Path: cookie.Path}
		c = append(c, &newcookie)
		collector.SetCookies(cookieURL, c)
	}
	return collector

}
func GetScrapeHttpConfig(kvKey string) ScrapeHttpConfig {
	db, _ := models.GetCommonDB()

	c := ScrapeHttpConfig{}
	var kv models.KV
	kv.Key = kvKey
	db.Find(&kv)
	json.Unmarshal([]byte(kv.Value), &c)
	return c
}

func SaveScrapeHttpConfig(kvKey string, config ScrapeHttpConfig) {
	var kv models.KV
	kv.Key = kvKey
	jsonStr, _ := json.MarshalIndent(config, "", "  ")
	kv.Value = string(jsonStr)
	kv.Save()
}

func GetAllScrapeHttpConfigs() []ScrapeHttpKeyAndConfig {
	db, _ := models.GetCommonDB()

	configList := []ScrapeHttpKeyAndConfig{}
	var kvs []models.KV
	db.Where("(`value` like '%headers%' and `value` like '%cookies%') or (`key` like '%-scraper' and `key` like '%-trailers')").Find(&kvs)
	for _, kv := range kvs {
		c := ScrapeHttpConfig{}
		json.Unmarshal([]byte(kv.Value), &c)
		configList = append(configList, ScrapeHttpKeyAndConfig{kv.Key, c})
	}
	return configList
}
