package tracker

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/model"
)

// The GitHub REST API has no endpoint to upload images to an issue body;
// `gh issue create --attach` does it. gh is an optional worker dependency,
// detected at runtime (binary on PATH whose help mentions --attach).

var ghAttach struct {
	sync.Mutex
	ok map[string]bool // resolved gh path -> supports --attach
}

// ghWithAttach returns the gh binary if it exists and supports --attach.
func ghWithAttach(ctx context.Context, env []string, dir string) (string, bool) {
	bin, err := exec.LookPath("gh")
	if err != nil {
		return "", false
	}
	ghAttach.Lock()
	defer ghAttach.Unlock()
	if v, ok := ghAttach.ok[bin]; ok {
		return bin, v
	}
	hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(hctx, bin, "issue", "create", "--help")
	cmd.Env, cmd.Dir = env, dir
	out, err := cmd.CombinedOutput()
	ok := err == nil && strings.Contains(string(out), "--attach")
	if ghAttach.ok == nil {
		ghAttach.ok = map[string]bool{}
	}
	ghAttach.ok[bin] = ok
	return bin, ok
}

var ghIssueURL = regexp.MustCompile(`https?://\S+/issues/(\d+)`)

// ghHost is the GitHub host for gh when the API is not api.github.com.
func (g *GitHubIssues) ghHost() string {
	if g.api.base == ghDefaultAPI {
		return ""
	}
	u, err := url.Parse(g.api.base)
	if err != nil || u.Host == "" || u.Host == "api.github.com" {
		return ""
	}
	return u.Host
}

func (g *GitHubIssues) redact(s string) string {
	if g.token == "" {
		return s
	}
	return strings.ReplaceAll(s, g.token, "[REDACTED]")
}

// createWithGH creates the issue with `gh issue create --attach` so the
// draft's images render inline. ok=false means the caller should fall back
// to the REST API (gh missing, without --attach, or failed before creating).
func (g *GitHubIssues) createWithGH(ctx context.Context, d model.TaskDraft, labels []string, assignee string) (model.Task, bool) {
	work := d.WorkDir
	if work == "" {
		tmp, err := os.MkdirTemp("", "drover-gh-")
		if err != nil {
			d.Warnf("gh: %v; images not attached to the issue", err)
			return model.Task{}, false
		}
		defer os.RemoveAll(tmp)
		work = tmp
	}
	dir, err := os.MkdirTemp(work, "gh-")
	if err != nil {
		d.Warnf("gh: %v; images not attached to the issue", err)
		return model.Task{}, false
	}
	defer os.RemoveAll(dir)
	// Environment from scratch: the token only lives in this process.
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"GH_CONFIG_DIR=" + filepath.Join(dir, "config"),
		"TMPDIR=" + dir,
		"GH_TOKEN=" + g.token,
		"GH_PROMPT_DISABLED=1",
		"GH_NO_UPDATE_NOTIFIER=1",
		"NO_COLOR=1",
	}
	repo := g.cfg.Owner + "/" + g.cfg.Repo
	if host := g.ghHost(); host != "" {
		env = append(env, "GH_HOST="+host, "GH_ENTERPRISE_TOKEN="+g.token)
		repo = host + "/" + repo
	}
	bin, ok := ghWithAttach(ctx, env, dir)
	if !ok {
		d.Warnf("gh unavailable; images not attached to the issue")
		return model.Task{}, false
	}
	paths := map[string]string{}
	var files []string
	for _, a := range d.Attachments {
		if _, dup := paths[a.ID]; dup || a.Path == "" {
			continue
		}
		if _, err := os.Stat(a.Path); err != nil {
			d.Warnf("attachment %s missing locally: %v", a.ID, err)
			continue
		}
		paths[a.ID] = a.Path
		files = append(files, a.Path)
	}
	if len(files) == 0 {
		return model.Task{}, false
	}
	body := attachments.RewriteLinks(d.Description, paths)
	bodyFile := filepath.Join(dir, "body.md")
	if err := os.WriteFile(bodyFile, []byte(body), 0o600); err != nil {
		d.Warnf("gh: %v; images not attached to the issue", err)
		return model.Task{}, false
	}
	args := []string{"issue", "create", "--repo", repo, "--title", d.Title, "--body-file", bodyFile}
	for _, f := range files {
		args = append(args, "--attach", f)
	}
	for _, l := range labels {
		args = append(args, "--label", l)
	}
	if assignee != "" {
		args = append(args, "--assignee", assignee)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Env, cmd.Dir = env, dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	m := ghIssueURL.FindStringSubmatch(stdout.String())
	if m == nil {
		d.Warnf("gh issue create failed (%v): %s; creating the issue via API without images", runErr, g.redact(truncate(stderr.String(), maxErrBody)))
		return model.Task{}, false
	}
	if runErr != nil {
		// gh prints the URL even when only some attachments failed.
		d.Warnf("gh issue create: some images may not have been attached: %s", g.redact(truncate(stderr.String(), maxErrBody)))
	}
	num, _ := strconv.Atoi(m[1])
	t, err := g.Get(ctx, strconv.Itoa(num))
	if err != nil {
		return model.Task{Key: strconv.Itoa(num), Title: d.Title, Description: body, URL: m[0], Status: "open", Type: "issue"}, true
	}
	return t, true
}
