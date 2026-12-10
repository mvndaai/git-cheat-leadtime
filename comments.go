package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
)

// copiedMarker tags comments this tool posted, so copying an already copied
// comment again keeps its original attribution instead of stacking a new one.
const copiedMarker = "<!-- copied by git-cheat-leadtime -->"

type ghUser struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

type issueComment struct {
	User      ghUser `json:"user"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
	HTMLURL   string `json:"html_url"`
}

type prReview struct {
	User        ghUser `json:"user"`
	Body        string `json:"body"`
	State       string `json:"state"`
	SubmittedAt string `json:"submitted_at"`
	HTMLURL     string `json:"html_url"`
}

type reviewComment struct {
	ID          int64  `json:"id"`
	InReplyToID int64  `json:"in_reply_to_id"`
	User        ghUser `json:"user"`
	Body        string `json:"body"`
	CreatedAt   string `json:"created_at"`
	HTMLURL     string `json:"html_url"`
	Path        string `json:"path"`
	DiffHunk    string `json:"diff_hunk"`
	Line        *int   `json:"line"` // nil when the comment is outdated
	StartLine   *int   `json:"start_line"`
	Side        string `json:"side"`
	StartSide   string `json:"start_side"`
	SubjectType string `json:"subject_type"` // "line" or "file"
}

// copyComments copies the old PR's conversation comments, review summaries
// and review threads to the new PR. Review threads go back on the same code
// when it can still be found in the new diff, otherwise they become regular
// comments that quote the code. Bot comments are skipped, since bots usually
// comment again on their own. Problems are reported as warnings: the comments
// stay on the old PR either way.
func copyComments(dir, upstream string, old *pullRequest, newURL string) {
	repo, oldNum, ok1 := parsePRURL(old.URL)
	_, newNum, ok2 := parsePRURL(newURL)
	if !ok1 || !ok2 {
		warn("can't tell the repo from %s and %s; comments were not copied", old.URL, newURL)
		return
	}

	comments, err := ghList[issueComment](dir, fmt.Sprintf("repos/%s/issues/%d/comments", repo, oldNum))
	if err != nil {
		warn("reading comments on #%d failed, so they were not copied: %v", oldNum, err)
		return
	}
	reviews, err := ghList[prReview](dir, fmt.Sprintf("repos/%s/pulls/%d/reviews", repo, oldNum))
	if err != nil {
		warn("reading reviews on #%d failed, so they were not copied: %v", oldNum, err)
		return
	}
	reviewComments, err := ghList[reviewComment](dir, fmt.Sprintf("repos/%s/pulls/%d/comments", repo, oldNum))
	if err != nil {
		warn("reading review comments on #%d failed, so they were not copied: %v", oldNum, err)
		return
	}

	// Conversation comments and review summaries, oldest first.
	type post struct{ when, body string }
	var posts []post
	for _, c := range comments {
		if isBot(c.User) || strings.TrimSpace(c.Body) == "" {
			continue
		}
		posts = append(posts, post{c.CreatedAt, copiedMarker + "\n" + entry(c.User.Login, "commented", c.CreatedAt, c.HTMLURL, oldNum, c.Body)})
	}
	for _, r := range reviews {
		if isBot(r.User) || r.State == "PENDING" || strings.TrimSpace(r.Body) == "" {
			continue
		}
		verb := "reviewed"
		switch r.State {
		case "APPROVED":
			verb = "approved"
		case "CHANGES_REQUESTED":
			verb = "requested changes"
		}
		posts = append(posts, post{r.SubmittedAt, copiedMarker + "\n" + entry(r.User.Login, verb, r.SubmittedAt, r.HTMLURL, oldNum, r.Body)})
	}
	sort.SliceStable(posts, func(i, j int) bool { return posts[i].when < posts[j].when })

	// Review threads: replies point at the thread's first comment.
	threads := map[int64][]reviewComment{}
	var roots []int64
	for _, c := range reviewComments {
		root := c.ID
		if c.InReplyToID != 0 {
			root = c.InReplyToID
		}
		if _, ok := threads[root]; !ok {
			roots = append(roots, root)
		}
		threads[root] = append(threads[root], c)
	}

	if len(posts) == 0 && len(roots) == 0 {
		return
	}
	fmt.Printf("copying %d comment(s) and %d review thread(s) from #%d\n", len(posts), len(roots), oldNum)

	head, _ := git(dir, "rev-parse", "HEAD")
	base, _ := git(dir, "merge-base", "HEAD", upstream)
	var failed int
	first := true
	pause := func() {
		// GitHub rate limits bursts of new content; space the posts out.
		if !first {
			time.Sleep(time.Second)
		}
		first = false
	}

	for _, p := range posts {
		pause()
		if err := ghPost(dir, fmt.Sprintf("repos/%s/issues/%d/comments", repo, newNum), map[string]any{"body": p.body}); err != nil {
			warn("copying a comment failed: %v", err)
			failed++
		}
	}
	for _, root := range roots {
		thread := threads[root]
		body := threadBody(thread, oldNum)
		if body == "" {
			continue
		}
		pause()
		if postInline(dir, repo, newNum, head, base, thread[0], body) {
			continue
		}
		// The code isn't in the new diff any more; post it as a regular
		// comment that shows where it was.
		if err := ghPost(dir, fmt.Sprintf("repos/%s/issues/%d/comments", repo, newNum),
			map[string]any{"body": locationHeader(thread[0]) + body}); err != nil {
			warn("copying a review thread on %s failed: %v", thread[0].Path, err)
			failed++
		}
	}
	if failed > 0 {
		warn("%d comment(s) could not be copied; they are still on %s", failed, old.URL)
	}
}

// postInline tries to post body as a review comment on the new PR at the
// spot where c was on the old one. It returns false if that spot can't be
// found or GitHub rejects it (usually because the line isn't in the diff).
func postInline(dir, repo string, newNum int, head, base string, c reviewComment, body string) bool {
	payload := map[string]any{"body": body, "commit_id": head, "path": c.Path}
	if c.SubjectType == "file" {
		payload["subject_type"] = "file"
	} else {
		if c.Line == nil {
			return false // outdated on the old PR already
		}
		rev := head
		if c.Side == "LEFT" {
			rev = base
		}
		line, ok := relocate(dir, rev, c)
		if !ok {
			return false
		}
		side := c.Side
		if side == "" {
			side = "RIGHT"
		}
		payload["line"] = line
		payload["side"] = side
		if c.StartLine != nil && *c.StartLine < *c.Line {
			startSide := c.StartSide
			if startSide == "" {
				startSide = side
			}
			payload["start_line"] = *c.StartLine + line - *c.Line
			payload["start_side"] = startSide
		}
	}
	return ghPost(dir, fmt.Sprintf("repos/%s/pulls/%d/comments", repo, newNum), payload) == nil
}

// relocate finds the line in rev's copy of c.Path that c was on. The rebase
// may have shifted lines, so it looks for the commented line's text (the last
// line of the diff hunk) and picks the match closest to the old line number.
func relocate(dir, rev string, c reviewComment) (int, bool) {
	want, ok := hunkLastLine(c.DiffHunk)
	if !ok {
		return *c.Line, true // nothing to check against; try the same line
	}
	data, err := git(dir, "show", rev+":"+c.Path)
	if err != nil {
		return 0, false
	}
	best := 0
	for i, l := range strings.Split(data, "\n") {
		if strings.TrimRight(l, "\r") != want {
			continue
		}
		if n := i + 1; best == 0 || abs(n-*c.Line) < abs(best-*c.Line) {
			best = n
		}
	}
	return best, best != 0
}

func hunkLastLine(hunk string) (string, bool) {
	lines := strings.Split(strings.TrimRight(hunk, "\n"), "\n")
	last := lines[len(lines)-1]
	if last == "" || strings.HasPrefix(last, "@@") || strings.HasPrefix(last, `\`) {
		return "", false
	}
	return strings.TrimRight(last[1:], "\r"), true
}

// threadBody joins a review thread into one comment, so it is one thread on
// the new PR too. It returns "" if every comment in it was from a bot.
func threadBody(thread []reviewComment, oldNum int) string {
	var parts []string
	for _, c := range thread {
		if isBot(c.User) || strings.TrimSpace(c.Body) == "" {
			continue
		}
		verb := "commented"
		if len(parts) > 0 {
			verb = "replied"
		}
		parts = append(parts, entry(c.User.Login, verb, c.CreatedAt, c.HTMLURL, oldNum, c.Body))
	}
	if len(parts) == 0 {
		return ""
	}
	return copiedMarker + "\n" + strings.Join(parts, "\n\n---\n\n")
}

// entry attributes body to login. Logins are bold rather than @mentioned so
// copying doesn't notify everyone again. A body this tool already copied keeps
// the attribution it has.
func entry(login, verb, when, url string, oldNum int, body string) string {
	if rest, ok := strings.CutPrefix(body, copiedMarker); ok {
		return strings.TrimLeft(rest, "\n")
	}
	return fmt.Sprintf("**%s** %s on [#%d](%s) (%s):\n\n%s", login, verb, oldNum, url, day(when), body)
}

// locationHeader says where a review thread was, with the end of its diff
// hunk, for threads that can't go back on the code.
func locationHeader(c reviewComment) string {
	where := "`" + c.Path + "`"
	if c.SubjectType != "file" {
		line := c.Line
		if line == nil {
			line = c.StartLine
		}
		if line != nil {
			where += fmt.Sprintf(" line %d", *line)
		}
	}
	h := fmt.Sprintf("On %s (not in the new diff):\n", where)
	if hunk := strings.TrimRight(c.DiffHunk, "\n"); hunk != "" {
		lines := strings.Split(hunk, "\n")
		if len(lines) > 5 {
			lines = lines[len(lines)-5:]
		}
		h += "````diff\n" + strings.Join(lines, "\n") + "\n````\n"
	}
	return h + "\n"
}

var prURL = regexp.MustCompile(`^https?://[^/]+/([^/]+/[^/]+)/pull/(\d+)`)

// parsePRURL returns the OWNER/REPO and number from a PR's URL.
func parsePRURL(url string) (repo string, num int, ok bool) {
	m := prURL.FindStringSubmatch(strings.TrimSpace(url))
	if m == nil {
		return "", 0, false
	}
	fmt.Sscan(m[2], &num)
	return m[1], num, true
}

// ghList fetches every page of a GitHub API list. With --paginate, gh prints
// one JSON array per page, back to back.
func ghList[T any](dir, path string) ([]T, error) {
	out, err := gh(dir, "api", "--paginate", path)
	if err != nil {
		return nil, err
	}
	var all []T
	dec := json.NewDecoder(strings.NewReader(out))
	for {
		var page []T
		if err := dec.Decode(&page); err == io.EOF {
			return all, nil
		} else if err != nil {
			return nil, fmt.Errorf("can't read gh output: %v", err)
		}
		all = append(all, page...)
	}
}

func ghPost(dir, path string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = ghInput(dir, bytes.NewReader(data), "api", "-X", "POST", path, "--input", "-")
	return err
}

func isBot(u ghUser) bool {
	return u.Type == "Bot" || strings.HasSuffix(u.Login, "[bot]")
}

func day(timestamp string) string {
	if len(timestamp) >= 10 {
		return timestamp[:10]
	}
	return timestamp
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
