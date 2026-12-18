package main

// RSS/Atom reader for the PlainApp page: subscriptions live in
// ~/.config/fedlet/plainapp/feeds.json, the fetched items are cached in
// memory. Fetching is server-side, so the URL must be http(s).

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// plainFeed is one subscription.
type plainFeed struct {
	ID      string `json:"id"`
	URL     string `json:"url"`
	Title   string `json:"title,omitempty"`
	Created int64  `json:"created"`
}

// plainFeedItem is one parsed entry.
type plainFeedItem struct {
	Feed    string `json:"feed"`
	Title   string `json:"title"`
	Link    string `json:"link"`
	PubDate int64  `json:"pub_date,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// rssDoc covers RSS 2.0 and Atom with one tolerant structure.
type rssDoc struct {
	Channel struct {
		Title string `xml:"title"`
		Items []struct {
			Title   string `xml:"title"`
			Link    string `xml:"link"`
			PubDate string `xml:"pubDate"`
			Desc    string `xml:"description"`
		} `xml:"item"`
	} `xml:"channel"`
	Title   string `xml:"title"`
	Entries []struct {
		Title string `xml:"title"`
		Links []struct {
			Href string `xml:"href,attr"`
			Rel  string `xml:"rel,attr"`
		} `xml:"link"`
		Updated string `xml:"updated"`
		Summary string `xml:"summary"`
		Content string `xml:"content"`
	} `xml:"entry"`
}

// plainTagRe strips HTML tags from feed descriptions.
var plainTagRe = regexp.MustCompile(`<[^>]*>`)

// stripTags removes markup and caps the text.
func stripTags(s string) string {
	s = plainTagRe.ReplaceAllString(s, " ")
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300])
	}
	return s
}

// plainFeedTime parses the common RSS/Atom date layouts.
func plainFeedTime(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	for _, layout := range []string{
		time.RFC1123Z, time.RFC1123, time.RFC3339, time.RFC822Z, time.RFC822,
		"Mon, 2 Jan 2006 15:04:05 -0700", "2006-01-02T15:04:05Z",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Unix()
		}
	}
	return 0
}

// parseFeed extracts items and the feed title from RSS or Atom XML.
func parseFeed(feedURL string, data []byte) ([]plainFeedItem, string, error) {
	var doc rssDoc
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, "", err
	}
	title := strings.TrimSpace(doc.Channel.Title)
	if title == "" {
		title = strings.TrimSpace(doc.Title)
	}
	items := make([]plainFeedItem, 0, len(doc.Channel.Items)+len(doc.Entries))
	for _, it := range doc.Channel.Items {
		items = append(items, plainFeedItem{
			Feed: feedURL, Title: strings.TrimSpace(it.Title),
			Link: strings.TrimSpace(it.Link), PubDate: plainFeedTime(it.PubDate),
			Summary: stripTags(it.Desc),
		})
	}
	for _, e := range doc.Entries {
		link := ""
		for _, l := range e.Links {
			if l.Rel == "" || l.Rel == "alternate" {
				link = l.Href
				break
			}
		}
		if link == "" && len(e.Links) > 0 {
			link = e.Links[0].Href
		}
		sum := e.Summary
		if sum == "" {
			sum = e.Content
		}
		items = append(items, plainFeedItem{
			Feed: feedURL, Title: strings.TrimSpace(e.Title),
			Link: link, PubDate: plainFeedTime(e.Updated), Summary: stripTags(sum),
		})
	}
	return items, title, nil
}

// plainFeedsFile is the subscription store.
func plainFeedsFile() string {
	return filepath.Join(plainDataDirFn(), "feeds.json")
}

// plainLoadFeeds reads the subscriptions (missing file = empty).
func plainLoadFeeds() []plainFeed {
	b, err := os.ReadFile(plainFeedsFile())
	if err != nil {
		return nil
	}
	var list []plainFeed
	if json.Unmarshal(b, &list) != nil {
		return nil
	}
	return list
}

// plainSaveFeeds writes the subscriptions.
func plainSaveFeeds(list []plainFeed) error {
	if err := os.MkdirAll(plainDataDirFn(), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(plainFeedsFile(), b, 0600)
}

// plainFetchFeed downloads one feed (http(s) only, 10s, 2MB cap).
func plainFetchFeed(rawURL string) ([]byte, error) {
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return nil, errors.New("only http/https feed URLs allowed")
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "fedlet-plainapp/1.0")
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml, */*")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("feed http " + resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

// cached items shared by rss/fetch and rss/items.
var (
	plainRSSMu    sync.Mutex
	plainRSSItems []plainFeedItem
	plainRSSAt    time.Time
)

// plainRSSList returns the subscriptions.
func plainRSSList(p map[string]any) (any, error) {
	return map[string]any{"success": true, "feeds": plainLoadFeeds()}, nil
}

// plainRSSAdd subscribes to one feed, resolving its title best-effort.
func plainRSSAdd(p map[string]any) (any, error) {
	u := plainStr(p, "url")
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, errors.New("only http/https feed URLs allowed")
	}
	title := ""
	if data, err := plainFetchFeed(u); err == nil {
		if _, t, perr := parseFeed(u, data); perr == nil {
			title = t
		}
	}
	list := append(plainLoadFeeds(), plainFeed{ID: strconv.FormatInt(time.Now().UnixNano(), 36), URL: u, Title: title, Created: time.Now().Unix()})
	if err := plainSaveFeeds(list); err != nil {
		return nil, err
	}
	return map[string]any{"success": true, "title": title}, nil
}

// plainRSSRemove drops one subscription.
func plainRSSRemove(p map[string]any) (any, error) {
	id := plainStr(p, "id")
	list := plainLoadFeeds()
	out := make([]plainFeed, 0, len(list))
	for _, f := range list {
		if f.ID != id {
			out = append(out, f)
		}
	}
	if err := plainSaveFeeds(out); err != nil {
		return nil, err
	}
	return map[string]any{"success": true}, nil
}

// plainRSSFetch refreshes every subscription and caches the items.
func plainRSSFetch(p map[string]any) (any, error) {
	feeds := plainLoadFeeds()
	items := make([]plainFeedItem, 0, 64)
	errs := map[string]string{}
	for _, f := range feeds {
		data, err := plainFetchFeed(f.URL)
		if err != nil {
			errs[f.URL] = err.Error()
			continue
		}
		parsed, _, perr := parseFeed(f.URL, data)
		if perr != nil {
			errs[f.URL] = perr.Error()
			continue
		}
		items = append(items, parsed...)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].PubDate > items[j].PubDate })
	if len(items) > 200 {
		items = items[:200]
	}
	plainRSSMu.Lock()
	plainRSSItems = items
	plainRSSAt = time.Now()
	plainRSSMu.Unlock()
	return map[string]any{"success": true, "count": len(items), "errors": errs}, nil
}

// plainRSSItemsReply returns the cached items.
func plainRSSItemsReply(p map[string]any) (any, error) {
	plainRSSMu.Lock()
	items, at := plainRSSItems, plainRSSAt
	plainRSSMu.Unlock()
	out := map[string]any{"success": true, "items": items}
	if !at.IsZero() {
		out["fetched_at"] = at.Unix()
	}
	return out, nil
}
