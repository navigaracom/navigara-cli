package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/navigaracom/navigara-cli/internal/session"
	"github.com/navigaracom/navigara-cli/internal/telemetry"
)

// exportSessions rebuilds each selected session's telemetry, writes the OTLP bodies and,
// unless --dry-run, posts them to the Navigara OTLP endpoint.
func exportSessions(ctx context.Context, opts options, stdout, stderr io.Writer) int {
	ctx, stop := interruptible(ctx)
	defer stop()
	progress := newUploadProgress(stderr)
	defer progress.stop()
	stdout, stderr = progressWriter{stdout, progress.stop}, progressWriter{stderr, progress.stop}
	if opts.resume != "" {
		return resumeUpload(ctx, opts, stdout, stderr, progress.sent, progress.retry)
	}
	return uploadSessions(ctx, opts, stdout, stderr, progress.prepared, progress.sent, progress.retry)
}

// exportSessionsWithProgress reports discovered and inspected sessions without
// affecting export order or output.
func exportSessionsWithProgress(ctx context.Context, opts options, stdout, stderr io.Writer, progress func(done, total int)) int {
	return uploadSessions(ctx, opts, stdout, stderr, progress, nil, nil)
}

func uploadSessions(ctx context.Context, opts options, stdout, stderr io.Writer, progress, uploaded func(done, total int), retried func(string)) (code int) {
	requested := opts
	if err := prepareUploadAccount(ctx, &opts, stderr); err != nil {
		fmt.Fprintln(stderr, "navigara:", err)
		return 1
	}
	var sender *sender
	if opts.send {
		sender = newSender(opts.url, opts.token)
		if retried != nil {
			sender.retried = retried
		}
		sender.explicitKey = requested.url != "" || requested.token != "" || requested.tokenExplicit
		if err := sender.validate(); err != nil {
			fmt.Fprintln(stderr, "navigara:", err)
			return 2
		}
		if err := sender.checkSetup(ctx); err != nil {
			fmt.Fprintln(stderr, "navigara:", err)
			return 1
		}
	}
	wantClaude := opts.source == "all" || opts.source == "claude"
	wantCodex := opts.source == "all" || opts.source == "codex"
	// Copilot is opt-in: the wizard and MDM run source all and configure only Claude Code and Codex.
	wantCopilot := opts.source == "copilot"
	claudeSince, codexSince, copilotSince := opts.sinceFor("claude"), opts.sinceFor("codex"), opts.sinceFor("copilot")
	claudeHome, codexHome, err := toolHomes(opts.claudeHome, opts.codexHome)
	if (wantClaude && claudeHome == "") || (wantCodex && codexHome == "") {
		fmt.Fprintln(stderr, "navigara:", err)
		return 1
	}
	copilotHome, err := copilotHome(opts.copilotHome)
	if wantCopilot && copilotHome == "" {
		fmt.Fprintln(stderr, "navigara:", err)
		return 1
	}
	for _, tool := range []struct {
		name, home string
		selected   bool
		explicit   bool
	}{
		{"Claude Code", claudeHome, wantClaude, opts.claudeHome != ""},
		{"Codex", codexHome, wantCodex, opts.codexHome != ""},
		{"Copilot", copilotHome, wantCopilot, opts.copilotHome != ""},
	} {
		if !tool.selected || !tool.explicit {
			continue
		}
		info, err := os.Stat(tool.home)
		if err != nil {
			fmt.Fprintf(stderr, "navigara: %s home %q: %v\n", tool.name, tool.home, err)
			return 1
		}
		if !info.IsDir() {
			fmt.Fprintf(stderr, "navigara: %s home %q: not a directory\n", tool.name, tool.home)
			return 1
		}
	}
	// A missing $CLAUDE_CONFIG_DIR or $CODEX_HOME is reported before anything else: history the
	// user expects there is not read, and no email can fix that.
	for _, tool := range []struct {
		name, home, flag, env string
		want                  *bool
	}{
		{"Claude Code", claudeHome, opts.claudeHome, "CLAUDE_CONFIG_DIR", &wantClaude},
		{"Codex", codexHome, opts.codexHome, "CODEX_HOME", &wantCodex},
		{"Copilot", copilotHome, opts.copilotHome, "COPILOT_HOME", &wantCopilot},
	} {
		source := homeSource(tool.flag, tool.env)
		if !*tool.want || source == "" {
			continue
		}
		if _, err := os.Stat(tool.home); errors.Is(err, fs.ErrNotExist) {
			*tool.want = false
			fmt.Fprintf(stderr, "navigara: skipping %s: home %q%s does not exist\n", tool.name, tool.home, source)
		}
	}
	var copilotPaths []string
	if wantCopilot {
		// Glob fails only on a bad pattern; a missing home has no sessions.
		copilotPaths, _ = telemetry.CopilotSessions(copilotHome)
	}
	ident := telemetry.ReadIdentity(claudeHome, codexHome)
	if wantCopilot {
		ident.CopilotEmail = gitEmail()
	}
	if opts.email != "" {
		ident = ident.WithEmail(opts.email)
	}
	// Each tool needs its own signed-in email: one tool's account says nothing about the other's.
	claudeOK := ident.Email != "" || opts.allowAnonymous
	codexOK := ident.CodexEmail != "" || opts.allowAnonymous
	copilotOK := ident.CopilotEmail != "" || opts.allowAnonymous
	anyOK := wantClaude && claudeOK || wantCodex && codexOK || wantCopilot && copilotOK
	if (wantClaude || wantCodex || wantCopilot) && !anyOK {
		fmt.Fprintln(stderr, "navigara: no signed-in email found; pass --email or --allow-anonymous")
		return 2
	}
	if wantClaude && !claudeOK {
		fmt.Fprintln(stderr, "navigara: skipping Claude Code: no signed-in email; pass --email or --allow-anonymous")
		wantClaude = false
	}
	if wantCodex && !codexOK {
		fmt.Fprintln(stderr, "navigara: skipping Codex: no signed-in email; pass --email or --allow-anonymous")
		wantCodex = false
	}
	if wantCopilot && !copilotOK {
		fmt.Fprintln(stderr, "navigara: skipping Copilot: no git user.email; pass --email or --allow-anonymous")
		wantCopilot = false
	}
	if !opts.humanSummary {
		var emails []string
		for _, e := range []struct {
			want  bool
			email string
		}{{wantClaude, ident.Email}, {wantCodex, ident.CodexEmail}, {wantCopilot, ident.CopilotEmail}} {
			if e.want && e.email != "" && !slices.Contains(emails, e.email) {
				emails = append(emails, e.email)
			}
		}
		if len(emails) == 0 {
			fmt.Fprintln(stdout, "Sessions will be sent without an email.")
		} else {
			fmt.Fprintf(stdout, "Sessions will be attributed to %s.\n", strings.Join(emails, " and "))
		}
	}
	pinned := map[string]bool{}
	for _, id := range opts.sessions {
		pinned[id] = true
	}
	want := func(id string) bool { return len(pinned) == 0 || pinned[id] }

	repos := repositoryResolver()
	var reposMu sync.Mutex
	lookupRepo := func(cwd string) string {
		reposMu.Lock()
		defer reposMu.Unlock()
		return repos(cwd)
	}
	lookupCommits := commitLookup(ident.Email)
	// Copilot keeps no account email; its identity is the git user.email, which authors the commits.
	lookupCopilotCommits := commitLookup(ident.CopilotEmail)
	type job struct {
		source, id, path string
		build            func() (*telemetry.Session, error)
	}
	var jobs []job
	// Unreadable history is skipped and reported at the end. The run fails only when no session in
	// the filters was exported: an unreadable file may hold the sessions the filters ask for.
	var skipped []string
	skippedTool := func(tool string) {
		if opts.skippedTools != nil {
			opts.skippedTools[tool] = true
		}
	}
	// A missing default home has no history to read.
	if _, err := os.Stat(claudeHome); wantClaude && opts.claudeHome == "" && errors.Is(err, fs.ErrNotExist) {
		wantClaude = false
	}
	if wantClaude {
		scan := session.Scan("claude", claudeHome, codexHome, func(path string) bool {
			if claudeSince.IsZero() {
				return false
			}
			subs, err := telemetry.ClaudeSubagents(path)
			if err != nil {
				return false
			}
			return stale(claudeSince, append([]string{path}, subs...)...)
		})
		for _, err := range scan.Errors {
			skipped = append(skipped, err.Error())
			skippedTool("claude")
		}
		seen := map[string]bool{}
		for _, r := range scan.Records {
			id, path := r.Session.SessionID, r.Path
			if seen[id] || !want(id) {
				continue
			}
			seen[id] = true
			jobs = append(jobs, job{"claude_code", id, path, func() (*telemetry.Session, error) {
				subs, err := telemetry.ClaudeSubagents(path)
				if err != nil {
					return nil, err
				}
				return telemetry.BuildClaude(telemetry.ClaudeInput{Path: path, Subagents: subs,
					Until: opts.until, Commits: lookupCommits}, ident, lookupRepo)
			}})
		}
	}
	if wantCodex {
		seen := map[string]bool{}
		paths, err := telemetry.CodexRollouts(codexHome)
		if err != nil {
			skippedTool("codex")
			if joined, ok := err.(interface{ Unwrap() []error }); ok {
				for _, err := range joined.Unwrap() {
					skipped = append(skipped, err.Error())
				}
			} else {
				skipped = append(skipped, err.Error())
			}
		}
		for _, path := range paths {
			if stale(codexSince, path) {
				continue
			}
			id, err := telemetry.CodexSessionID(path)
			if err != nil {
				skipped = append(skipped, err.Error())
				skippedTool("codex")
				continue
			}
			if seen[id] || !want(id) {
				continue
			}
			seen[id] = true
			jobs = append(jobs, job{"codex", id, path, func() (*telemetry.Session, error) {
				return telemetry.BuildCodex(path, ident, opts.until)
			}})
		}
	}
	if wantCopilot {
		for _, path := range copilotPaths {
			id := telemetry.CopilotSessionID(path)
			if stale(copilotSince, path) || !want(id) {
				continue
			}
			jobs = append(jobs, job{"copilot", id, path, func() (*telemetry.Session, error) {
				return telemetry.BuildCopilot(telemetry.CopilotInput{Path: path, Commits: lookupCopilotCommits}, ident, lookupRepo)
			}})
		}
	}
	reportSkipped := func() {
		if len(skipped) == 0 {
			return
		}
		fmt.Fprintf(stderr, "Skipped %d session files that could not be read:\n", len(skipped))
		for _, s := range skipped {
			fmt.Fprintln(stderr, "  "+s)
		}
	}
	if len(jobs) == 0 && len(skipped) > 0 {
		reportSkipped()
		return 1
	}
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].source != jobs[j].source {
			return jobs[i].source < jobs[j].source
		}
		return jobs[i].id < jobs[j].id
	})
	report := func(done int) {
		if progress != nil {
			progress(done, len(jobs))
		}
	}

	automaticOutput := opts.output == ""
	if automaticOutput {
		opts.output, err = os.MkdirTemp("", "navigara-sessions-")
	} else {
		err = os.Mkdir(opts.output, 0700)
	}
	if err != nil {
		fmt.Fprintf(stderr, "navigara: output %q: %v\n", opts.output, err)
		return 1
	}
	if automaticOutput && sender != nil {
		fmt.Fprintln(stdout, "Output:", opts.output)
	}
	report(0)
	// Prepare at most two sessions at a time, then encode and write their bodies
	// serially in sorted session order.
	counts := map[string]int{}
	exported, events, points, bodies := 0, 0, 0, 0
	defer func() {
		if code != 0 && bodies == 0 {
			os.Remove(opts.output) // Nothing to resume: drop the empty directory this run made.
		}
	}()
	compressor := gzip.NewWriter(io.Discard)
	defer compressor.Close()
	estimated, partial := 0, 0
	var lines []string
	batcher := telemetry.NewBatcher(func(b telemetry.Body) error {
		var compressed bytes.Buffer
		compressor.Reset(&compressed)
		if _, err := compressor.Write(b.Data); err != nil {
			return fmt.Errorf("encode: %w", err)
		}
		if err := compressor.Close(); err != nil {
			return fmt.Errorf("encode: %w", err)
		}
		data := compressed.Bytes()
		kind := strings.TrimPrefix(b.Path, "/v1/")
		counts[kind]++
		bodies++
		path := filepath.Join(opts.output, fmt.Sprintf("%s-%06d.json.gz", kind, counts[kind]))
		if err := writeRequest(path, data); err != nil {
			return fmt.Errorf("output %q: %w", path, err)
		}
		return nil
	})
	interrupted := func() int {
		fmt.Fprintln(stderr, "navigara: interrupted; the output is incomplete")
		return exitInterrupted
	}
	for index := 0; index < len(jobs); index += 2 {
		if ctx.Err() != nil {
			return interrupted()
		}
		pairSize := 2
		if remaining := len(jobs) - index; remaining < pairSize {
			pairSize = remaining
		}
		prepared := make([]struct {
			s   *telemetry.Session
			err error
		}, pairSize)
		var wg sync.WaitGroup
		wg.Add(pairSize)
		for pairIndex := 0; pairIndex < pairSize; pairIndex++ {
			go func(pairIndex int) {
				defer wg.Done()
				prepared[pairIndex].s, prepared[pairIndex].err = jobs[index+pairIndex].build()
			}(pairIndex)
		}
		wg.Wait()
		for pairIndex := 0; pairIndex < pairSize; pairIndex++ {
			j := jobs[index+pairIndex]
			s, err := prepared[pairIndex].s, prepared[pairIndex].err
			if err != nil {
				skipped = append(skipped, fmt.Sprintf("%q: %v", j.path, err))
				skippedTool(strings.TrimSuffix(j.source, "_code"))
				report(index + pairIndex + 1)
				continue
			}
			if n := s.Missing[telemetry.MissingUnreadable]; n > 0 {
				skipped = append(skipped, fmt.Sprintf("%q: %d unreadable subagent transcripts", j.path, n))
				skippedTool(strings.TrimSuffix(j.source, "_code"))
			}
			since := map[string]time.Time{"claude_code": claudeSince, "codex": codexSince, "copilot": copilotSince}[j.source]
			s.Within(since, opts.until)
			if len(s.Events) == 0 && len(s.Points) == 0 && len(s.Spans) == 0 {
				report(index + pairIndex + 1)
				continue
			}
			err = telemetry.Encode(s, batcher.Add)
			if err != nil && ctx.Err() != nil {
				return interrupted()
			}
			if err != nil {
				fmt.Fprintf(stderr, "navigara: %q: %v\n", j.path, err)
				return 1
			}
			exported++
			events += len(s.Events)
			points += len(s.Points) + len(s.Spans)
			if s.Estimated {
				estimated++
			}
			if len(s.Missing) > 0 {
				partial++
			}
			report(index + pairIndex + 1)
			if opts.humanSummary {
				continue
			}
			note := ""
			if s.Estimated {
				note = ", cost estimated"
			}
			reasons := make([]string, 0, len(s.Missing))
			for reason := range s.Missing {
				reasons = append(reasons, reason)
			}
			sort.Strings(reasons)
			for _, reason := range reasons {
				note += fmt.Sprintf(", missing %s %d", reason, s.Missing[reason])
			}
			lines = append(lines, fmt.Sprintf("%s %s: activity events %d, usage measurements %d%s", s.Source, s.SessionID, len(s.Events), len(s.Points)+len(s.Spans), note))
		}
	}
	if ctx.Err() != nil {
		return interrupted()
	}
	if err := batcher.Flush(); err != nil {
		if ctx.Err() != nil {
			return interrupted()
		}
		fmt.Fprintf(stderr, "navigara: %v\n", err)
		return 1
	}
	if opts.humanSummary {
		fmt.Fprintf(stdout, "%d sessions ready to import (%d activity events, %d usage measurements).\n", exported, events, points)
		if estimated > 0 || partial > 0 {
			fmt.Fprintf(stdout, "%d sessions have estimated costs; %d have fields unavailable in local history.\n", estimated, partial)
		}
	} else {
		for _, line := range lines {
			fmt.Fprintln(stdout, line)
		}
		fmt.Fprintf(stdout, "Sessions: %d. Upload batches: %d. Activity events: %d. Usage measurements: %d.\n", exported, bodies, events, points)
	}
	reportSkipped()
	if exported == 0 && len(skipped) > 0 {
		return 1
	}
	if sender == nil {
		if !opts.humanSummary {
			fmt.Fprintf(stdout, "Dry run: nothing was sent. Request bodies are in %s.\n", opts.output)
		}
		return 0
	}
	if err := saveSetupBatches(opts.output, opts.url, opts.organizationID); err != nil {
		fmt.Fprintf(stderr, "navigara: output %q: %v\n", opts.output, err)
		return 1
	}
	return sendUpload(ctx, sender, opts.output, requested, stdout, stderr, uploaded)
}

// resumeUpload sends the batches of an earlier upload that the receiver has not accepted.
func resumeUpload(ctx context.Context, opts options, stdout, stderr io.Writer, uploaded func(done, total int), retried func(string)) int {
	requested := opts
	opts.send = true
	m, err := loadSetupBatches(opts.resume)
	if err != nil {
		fmt.Fprintf(stderr, "navigara: %q: %v\n", opts.resume, err)
		return 1
	}
	// Check the frozen destination before any request carries a key.
	wrongDestination := func() int {
		fmt.Fprintf(stderr, "navigara: these upload batches belong to %s; resume them with --url %s or with navigara login for that host\n", m.URL, shellQuote(m.URL))
		return 1
	}
	if opts.url != "" && otlpBase(opts.url) != otlpBase(m.URL) {
		return wrongDestination()
	}
	if m.OrganizationID != "" && (opts.url != "" || opts.token != "" || opts.tokenExplicit) {
		fmt.Fprintln(stderr, "navigara: these upload batches were prepared with navigara login; resume them without --url and --token so the organization can be checked")
		return 1
	}
	if err := prepareUploadAccount(ctx, &opts, stderr); err != nil {
		fmt.Fprintln(stderr, "navigara:", err)
		return 1
	}
	if otlpBase(opts.url) != otlpBase(m.URL) {
		return wrongDestination()
	}
	if m.OrganizationID != "" && m.OrganizationID != opts.organizationID {
		fmt.Fprintln(stderr, "navigara: these upload batches belong to a different organization; run navigara login and select it")
		return 1
	}
	s := newSender(opts.url, opts.token)
	s.retried = retried
	s.explicitKey = requested.url != "" || requested.token != "" || requested.tokenExplicit
	if err := s.validate(); err != nil {
		fmt.Fprintln(stderr, "navigara:", err)
		return 2
	}
	if err := s.checkSetup(ctx); err != nil {
		fmt.Fprintln(stderr, "navigara:", err)
		return 1
	}
	return sendUpload(ctx, s, opts.resume, requested, stdout, stderr, uploaded)
}

// sendUpload sends the unsent batches in dir with the wizard's parallel sender. On failure it
// prints the command that sends the rest.
func sendUpload(ctx context.Context, s *sender, dir string, requested options, stdout, stderr io.Writer, uploaded func(done, total int)) int {
	err := sendSetupBatches(ctx, dir, s, uploaded, true)
	if err == nil {
		fmt.Fprintf(stdout, "Navigara received %d upload batches.\n", s.sent)
		return 0
	}
	code := 1
	if ctx.Err() != nil {
		err, code = errors.New("interrupted"), exitInterrupted
	}
	cmd := "navigara sessions upload --resume " + shellQuote(dir)
	if requested.host != "" {
		cmd += " --host " + shellQuote(requested.host)
	}
	if requested.url != "" {
		cmd += " --url " + shellQuote(requested.url)
	}
	if requested.tokenExplicit {
		cmd += " --token <Analytics Ingestor key>"
	}
	fmt.Fprintf(stderr, "navigara: %v\nTo send the remaining batches, run:\n  %s\n", err, cmd)
	return code
}

// staleMargin covers coarse file times (1 s on HFS+) and the points a builder stamps just after
// the last record, such as cost-state residue at the session end plus 1 ms.
const staleMargin = time.Minute

// stale reports whether every file ends well before since, so none can hold a record in the
// window. Skipping them keeps a short --last from reading the whole history. A file counts only
// when both its write time and its newest tail record are old: a network file system can stamp
// write times by a clock that differs from the tool's.
func stale(since time.Time, paths ...string) bool {
	if since.IsZero() {
		return false
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil || !info.ModTime().Add(staleMargin).Before(since) {
			return false
		}
		if last := lastRecordTime(path); last.IsZero() || !last.Add(staleMargin).Before(since) {
			return false
		}
	}
	return true
}

// lastRecordTime is the newest record time in the last 64 KiB of a JSONL history, counting a
// Claude Code cost-state row's process start. It is zero when that tail holds no complete
// timestamped record, for example inside one very long record.
func lastRecordTime(path string) time.Time {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return time.Time{}
	}
	start := max(info.Size()-64<<10, 0)
	buf := make([]byte, info.Size()-start)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return time.Time{}
	}
	lines := bytes.Split(buf, []byte("\n"))
	if start > 0 {
		lines = lines[1:]
	}
	var last time.Time
	for _, line := range lines {
		var row struct {
			Timestamp string `json:"timestamp"`
			StartTime int64  `json:"startTime"`
		}
		if json.Unmarshal(line, &row) != nil {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, row.Timestamp); err == nil && t.After(last) {
			last = t
		}
		if t := time.UnixMilli(row.StartTime); row.StartTime > 0 && t.After(last) {
			last = t
		}
	}
	return last
}

// gitEmail is the git user.email, the only identity Copilot CLI history can be attributed to.
var gitEmail = func() string {
	out, err := exec.Command("git", "config", "--get", "user.email").Output()
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(string(out)))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// repositoryResolver reads a working directory's origin remote, as Claude Code reports it.
func repositoryResolver() func(cwd string) string {
	cache := map[string]string{}
	return func(cwd string) string {
		if cwd == "" {
			return ""
		}
		if url, ok := cache[cwd]; ok {
			return url
		}
		url := ""
		out, err := exec.Command("git", "-C", cwd, "config", "--get", "remote.origin.url").Output()
		if err == nil {
			if key := session.RepositoryKey(strings.TrimSpace(string(out))); key != "" {
				url = "https://" + key
			}
		}
		cache[cwd] = url
		return url
	}
}

// gzipBody compresses one OTLP body: the repeated attributes shrink it about 40 times.
func gzipBody(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeRequest(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

type commit struct {
	at time.Time
	telemetry.Commit
}

// commitIndex lists the signed-in user's commits per repository, once, from local refs; a
// repository's worktrees share them, so a commit made in another worktree is found too. The reflog
// keeps commits of deleted branches; Reachable tells an amended commit from its replacement.
// commitLookup lists the commits that email authored in a working directory's repository; jobs build in parallel.
func commitLookup(email string) func(cwd string, from, to time.Time) []telemetry.Commit {
	index := &commitIndex{email: email, byRepo: map[string][]commit{}}
	var mu sync.Mutex
	return func(cwd string, from, to time.Time) []telemetry.Commit {
		mu.Lock()
		defer mu.Unlock()
		return index.between(cwd, from, to)
	}
}

type commitIndex struct {
	email  string
	byRepo map[string][]commit
}

func (c *commitIndex) between(cwd string, from, to time.Time) []telemetry.Commit {
	if cwd == "" || c.email == "" {
		return nil
	}
	root, err := exec.Command("git", "-C", cwd, "rev-parse", "--git-common-dir").Output()
	if err != nil {
		return nil
	}
	key := strings.TrimSpace(string(root))
	if !filepath.IsAbs(key) {
		key = filepath.Join(cwd, key)
	}
	list, ok := c.byRepo[key]
	if !ok {
		reachable := map[string]bool{}
		if out, err := exec.Command("git", "-C", cwd, "rev-list", "--all").Output(); err == nil {
			for _, sha := range strings.Fields(string(out)) {
				reachable[sha] = true
			}
		}
		out, err := exec.Command("git", "-C", cwd, "log", "--all", "--reflog", "--format=%H%x1f%ct%x1f%ae%x1f%s").Output()
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				fields := strings.Split(line, "\x1f")
				if len(fields) != 4 || !strings.EqualFold(fields[2], c.email) {
					continue
				}
				if secs, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					list = append(list, commit{at: time.Unix(secs, 0).UTC(),
						Commit: telemetry.Commit{SHA: fields[0], Subject: fields[3], Reachable: reachable[fields[0]]}})
				}
			}
		}
		c.byRepo[key] = list
	}
	var found []telemetry.Commit
	seen := map[string]bool{}
	for _, cm := range list {
		if !cm.at.Before(from.Truncate(time.Second)) && !cm.at.After(to) && !seen[cm.SHA] {
			seen[cm.SHA] = true
			found = append(found, cm.Commit)
		}
	}
	return found
}
