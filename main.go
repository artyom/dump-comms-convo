package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

func main() {
	log.SetFlags(0)
	cache := flag.Bool("c", false, "cache result for 5 minutes"+
		"\n(you can also enable this with DUMP_COMMS_CONVO_CACHE=1 env)")
	flag.Parse()
	if v, _ := strconv.ParseBool(os.Getenv("DUMP_COMMS_CONVO_CACHE")); v && !*cache {
		*cache = v
	}
	if err := run(context.Background(), *cache, flag.Arg(0)); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, cache bool, convoURL string) error {
	pruneCache()
	if convoURL == "" {
		return errors.New("want comms thread or chat url as the first argument")
	}
	token := os.Getenv("COMMS_TOKEN")
	if token == "" {
		return errors.New("COMMS_TOKEN env must be set")
	}
	if cache {
		if b := readCache(convoURL); len(b) != 0 {
			_, err := os.Stdout.Write(b)
			return err
		}
	}
	switch {
	case commsThreadURL.MatchString(convoURL):
		return dumpThread(ctx, os.Stdout, cache, token, convoURL)
	case commsChatURL.MatchString(convoURL):
		return dumpChat(ctx, os.Stdout, cache, token, convoURL)
	}
	return fmt.Errorf("provided url matched neither comms thread (%v) nor chat (%v) urls", commsThreadURL, commsChatURL)
}

var commsThreadURL = regexp.MustCompile(`^\Qhttps://comms.todoist.com/\E(\d+)/ch/([a-zA-Z0-9]+)/t/([a-zA-Z0-9]+)/$`)

func dumpThread(ctx context.Context, w io.Writer, cache bool, token, convoURL string) error {
	m := commsThreadURL.FindStringSubmatch(convoURL)
	if m == nil {
		return fmt.Errorf("%q does not match %v", convoURL, commsThreadURL)
	}
	workspaceID := m[1]
	threadID := m[3]
	users, err := workspaceUsers(ctx, token, workspaceID)
	if err != nil {
		return fmt.Errorf("getting workspace users: %w", err)
	}
	uidToName := make(map[uint64]string)
	for _, u := range users {
		uidToName[u.Id] = cmp.Or(u.ShortName, u.FullName)
	}
	thread, err := getThread(ctx, token, threadID)
	if err != nil {
		return err
	}
	var comments []comment
	p := &commentsPaginator{token: token, workspace: workspaceID, thread: threadID}
	for p.next() {
		page, err := p.page(ctx)
		if err != nil {
			return fmt.Errorf("paginating through comments: %w", err)
		}
		comments = append(comments, page...)
	}
	slices.SortFunc(comments, func(a, b comment) int { return cmp.Compare(a.OrderIndex, b.OrderIndex) })
	var buf bytes.Buffer
	buf.WriteString("<post>\n")
	fmt.Fprintf(&buf, "<author>%s</author>", cmp.Or(uidToName[thread.Creator], "UNKNOWN USER"))
	fmt.Fprintf(&buf, "<date>%s</date>\n", thread.PostedAt().Format("Monday, 02 Jan 2006"))
	fmt.Fprintf(&buf, "# %s\n\n", thread.Title)
	fmt.Fprintln(&buf, clearMentions(thread.Text))
	buf.WriteString("</post>\n")
	for _, c := range comments {
		buf.WriteString("<comment>\n")
		fmt.Fprintf(&buf, "<author>%s</author>", cmp.Or(uidToName[c.Creator], "UNKNOWN USER"))
		fmt.Fprintf(&buf, "<date>%s</date>\n", c.PostedAt().Format("Monday, 02 Jan 2006"))
		fmt.Fprintln(&buf, clearMentions(c.Text))
		buf.WriteString("</comment>\n")
	}
	if cache {
		writeCache(convoURL, buf.Bytes())
	}
	_, err = buf.WriteTo(w)
	return err
}

var commsChatURL = regexp.MustCompile(`^\Qhttps://comms.todoist.com/\E(\d+)/msg/([a-zA-Z0-9]+)/$`)

func dumpChat(ctx context.Context, w io.Writer, cache bool, token, convoURL string) error {
	m := commsChatURL.FindStringSubmatch(convoURL)
	if m == nil {
		return fmt.Errorf("%q does not match %v", convoURL, commsChatURL)
	}
	const limit = 500
	u := url.URL{
		Scheme: "https",
		Host:   "comms.todoist.com",
		Path:   "/api/v3.9/conversation_messages/get",
		RawQuery: url.Values{
			"workspace_id":    []string{m[1]},
			"conversation_id": []string{m[2]},
			"limit":           []string{strconv.Itoa(limit)},
		}.Encode(),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status: %s", resp.Status)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		return fmt.Errorf("unexpected content-type: %q", ct)
	}
	dec := json.NewDecoder(resp.Body)
	var out []struct {
		Text      string `json:"content"`
		Author    string `json:"creator_name"`
		Timestamp int64  `json:"posted_ts"`
	}
	if err := dec.Decode(&out); err != nil {
		return err
	}
	var buf bytes.Buffer
	if len(out) == limit {
		buf.WriteString("(earlier messages not shown)\n\n")
	}
	for _, msg := range out {
		fmt.Fprintf(&buf, "<msg><author>%s</author>", msg.Author)
		fmt.Fprintf(&buf, "<date>%s</date>\n", time.Unix(msg.Timestamp, 0).Format("Monday, 02 Jan 2006 15:04"))
		fmt.Fprintln(&buf, clearMentions(msg.Text))
		buf.WriteString("</msg>\n")
	}
	if cache {
		writeCache(convoURL, buf.Bytes())
	}
	_, err = buf.WriteTo(w)
	return err
}

type thread struct {
	Title    string `json:"title"`
	Text     string `json:"content"`
	Creator  uint64 `json:"creator"`
	TsPosted uint64 `json:"posted_ts"`
}

func (t *thread) PostedAt() time.Time { return time.Unix(int64(t.TsPosted), 0) }

func getThread(ctx context.Context, token, id string) (*thread, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://comms.todoist.com/api/v3.9/threads/getone?id="+url.QueryEscape(id), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		return nil, fmt.Errorf("unexpected content-type: %q", ct)
	}
	var out thread
	err = json.NewDecoder(resp.Body).Decode(&out)
	return &out, err
}

type comment struct {
	OrderIndex int    `json:"obj_index"`
	Text       string `json:"content"`
	Creator    uint64 `json:"creator"`
	TsPosted   uint64 `json:"posted_ts"`
}

func (c *comment) PostedAt() time.Time { return time.Unix(int64(c.TsPosted), 0) }

type commentsPaginator struct {
	token, workspace, thread string

	minObjectIndex int
	done           bool
}

func (p *commentsPaginator) page(ctx context.Context) ([]comment, error) {
	if p.minObjectIndex < 0 {
		panic("p.minObjectIndex is negative: " + strconv.Itoa(p.minObjectIndex))
	}
	args := url.Values{
		"workspace_id": []string{p.workspace},
		"thread_id":    []string{p.thread},
		"limit":        []string{"500"},
	}
	if p.minObjectIndex != 0 {
		args["older_than_obj_index"] = []string{strconv.Itoa(p.minObjectIndex)}
	}
	u := url.URL{
		Scheme:   "https",
		Host:     "comms.todoist.com",
		Path:     "/api/v3.9/comments/get",
		RawQuery: args.Encode(),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		return nil, fmt.Errorf("unexpected content-type: %q", ct)
	}
	var out []comment
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b comment) int { return cmp.Compare(a.OrderIndex, b.OrderIndex) })
	if len(out) != 0 {
		p.minObjectIndex = out[0].OrderIndex
	}
	p.done = p.minObjectIndex == 0
	return out, nil
}

func (p *commentsPaginator) next() bool { return !p.done }

func workspaceUsers(ctx context.Context, token, id string) ([]user, error) {
	cacheFile := filepath.Join(cacheDir, fmt.Sprintf("users-%x.json", sha256.Sum256([]byte(id))))
	if f, err := os.Open(cacheFile); err == nil {
		defer f.Close()
		if fi, err := f.Stat(); err == nil && time.Since(fi.ModTime()) < 12*time.Hour {
			var out []user
			if json.NewDecoder(f).Decode(&out) == nil {
				return out, nil
			}
		}
		f.Close()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://comms.todoist.com/api/v3.9/workspace_users/get?id="+url.QueryEscape(id), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %s", resp.Status)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		return nil, fmt.Errorf("unexpected content-type: %q", ct)
	}
	dec := json.NewDecoder(resp.Body)
	var out []user
	if err = dec.Decode(&out); err != nil {
		return nil, err
	}
	if os.MkdirAll(filepath.Dir(cacheFile), 0700) == nil {
		if b, err := json.Marshal(out); err == nil {
			_ = os.WriteFile(cacheFile, b, 0666)
		}
	}
	return out, nil
}

type user struct {
	Id        uint64 `json:"id"`
	FullName  string `json:"full_name"`
	ShortName string `json:"short_name"`
}

var mentionRe = regexp.MustCompile(`\[(?<name>[^\]]+)\]\(comms-mention://\d+\)`)

func clearMentions(text string) string { return mentionRe.ReplaceAllString(text, "${name}") }

func writeCache(url string, data []byte) error {
	if cacheDir == "" {
		return errors.New("cache dir is unknown")
	}
	if url == "" || len(data) == 0 {
		return errors.New("both url and data must be non-empty")
	}
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cacheDir, urlToKey(url)), data, 0600)
}

func readCache(url string) []byte {
	if url == "" || cacheDir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(cacheDir, urlToKey(url)))
	if err == nil {
		return b
	}
	return nil
}

func urlToKey(url string) string { return fmt.Sprintf("%x.txt", sha256.Sum256([]byte(url))) }

func pruneCache() {
	if cacheDir == "" {
		return
	}
	root, err := os.OpenRoot(cacheDir)
	if err != nil {
		return
	}
	defer root.Close()
	threshold := time.Now().Add(-5 * time.Minute)
	fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(path, ".txt") {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.ModTime().Before(threshold) {
			_ = root.Remove(path)
		}
		return nil
	})
}

var cacheDir = filepath.Join(os.TempDir(), "dump-comms-convo")

func init() {
	flag.Usage = func() {
		w := flag.CommandLine.Output()
		fmt.Fprintf(w, "Usage: %s url\n", os.Args[0])
		fmt.Fprintln(w, "url is a Comms thread or chat url you can get with “Copy link to ...” action")
		flag.PrintDefaults()
	}
}
