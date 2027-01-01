// Package repocheck tests the rules in AGENTS.md that a computer can check.
package repocheck

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// repoFiles returns every text file that is in the repo or could be committed, by its path from the root.
func repoFiles(t *testing.T) map[string][]byte {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("git ls-files: %v", err)
		}
		t.Skipf("needs a git checkout: %v", err)
	}
	files, dirs := map[string][]byte{}, map[string]bool{}
	for _, name := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		path := filepath.Join(root, filepath.FromSlash(name))
		for dir := filepath.Dir(path); len(dir) >= len(root) && !dirs[dir]; dir = filepath.Dir(dir) {
			dirs[dir] = true
			_, _ = os.ReadDir(dir) // Makes go test run again, instead of using its cache, when a file is added.
		}
		data, err := os.ReadFile(path)
		if err != nil || bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 {
			continue // Deleted, a link to a folder, or not text.
		}
		files[name] = data
	}
	if len(files) < 100 {
		t.Fatalf("found only %d files", len(files))
	}
	return files
}

func lineOf(data []byte, offset int) int { return 1 + bytes.Count(data[:offset], []byte("\n")) }

// tagRe matches a game tag such as NOVA#1234. What comes before the name rules out web addresses.
var tagRe = regexp.MustCompile(`(?:^|[^\w./-])([A-Za-z0-9_][A-Za-z0-9_.-]{0,15})( ?)#([0-9]{4})\b`)

// Words that can come before a number, as in "issue #2048".
var notNames = []string{"bug", "code", "error", "issue", "issues", "line", "port", "pr", "prs", "pull", "request", "rfc", "step", "ticket"}

// Numbers that nobody would mistake for a real player's.
var madeUpNumbers = []string{"0001", "0002", "1111", "1234", "2222", "5678", "9999"}

// Made-up tags in older tests that need a mix of digits. Do not add to this list: use a number from above.
var madeUpTags = []string{
	"BLAZE#3142", "COMET#2864", "ECHO#0310", "LUNA#5123", "NOVA#7410", "PLAYER#1208", "QUARTZ#4120", "SPARK#5258",
}

// realTags returns where data has game tags that could belong to a real player.
func realTags(data []byte) (offsets []int) {
	for _, m := range tagRe.FindAllSubmatchIndex(data, -1) {
		name, spaced, number := string(data[m[2]:m[3]]), m[4] < m[5], string(data[m[6]:m[7]])
		if spaced && slices.Contains(notNames, strings.ToLower(name)) || !strings.ContainsFunc(name, unicode.IsLetter) ||
			slices.Contains(madeUpNumbers, number) || slices.Contains(madeUpTags, strings.ToUpper(name)+"#"+number) {
			continue
		}
		offsets = append(offsets, m[2])
	}
	return offsets
}

func TestNoRealPlayerTags(t *testing.T) {
	for name, data := range repoFiles(t) {
		for _, at := range realTags(data) {
			// The tag itself is left out, because CI logs are public too.
			t.Errorf("%s:%d has a game tag that could belong to a real player. This repo is public: use a made-up one such as ALICE#1234.",
				name, lineOf(data, at))
		}
	}
}

var (
	popupRe       = regexp.MustCompile(`\b(?:window|globalThis|self)\s*\.\s*(?:confirm|alert|prompt)\(|(?:^|[^.\w])(?:alert|prompt)\(`)
	bareConfirmRe = regexp.MustCompile(`(?:^|[^.\w])confirm\(`)
	// const confirm = …, function confirm(…), const { confirm } = useConfirmDialog(), and a confirm prop
	ownConfirmRe = regexp.MustCompile(`\b(?:const|let|function)\s+confirm\b|\bconfirm\??\s*[,}:]`)
	commentRe    = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`)
)

// popups returns where web code opens one of the browser's own dialogs.
func popups(code []byte) (offsets []int) {
	code = commentRe.ReplaceAllFunc(code, func(c []byte) []byte {
		return regexp.MustCompile(`[^\n]`).ReplaceAll(c, []byte(" ")) // Keeps every offset and line the same.
	})
	for _, m := range popupRe.FindAllIndex(code, -1) {
		offsets = append(offsets, m[1]-1)
	}
	if !ownConfirmRe.Match(code) {
		for _, m := range bareConfirmRe.FindAllIndex(code, -1) {
			offsets = append(offsets, m[1]-1)
		}
	}
	return offsets
}

func TestNoBrowserPopups(t *testing.T) {
	checked := 0
	for name, data := range repoFiles(t) {
		if !strings.HasPrefix(name, "web/src/") || !(strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".tsx")) {
			continue
		}
		checked++
		for _, at := range popups(data) {
			t.Errorf("%s:%d opens a browser pop-up. Use useConfirmDialog from web/src/components/ConfirmDialog.tsx.", name, lineOf(data, at))
		}
	}
	if checked < 20 {
		t.Fatalf("checked only %d web files", checked)
	}
}

var (
	// logMethods maps the methods that write a log line, or add to one, to where their keys start.
	logMethods = map[string]int{
		"Debug": 1, "Info": 1, "Warn": 1, "Error": 1, "With": 0,
		"Group": 1, "DebugContext": 2, "InfoContext": 2, "WarnContext": 2, "ErrorContext": 2, "Log": 3,
	}
	attrFuncs = []string{"Any", "String", "Int", "Int64", "Uint64", "Bool", "Time", "Duration", "Float64"}
	// Keys and values that say who a player is, or that let someone sign in as them.
	privateKeys = []string{
		"account", "account_id", "client_secret", "clip_title", "display_name", "email", "game_tag", "google_sub", "password",
		"player_name", "raw_tag", "requested_by_sub", "secret", "sub", "title", "token", "access_token", "refresh_token",
		"cab_token", "user", "user_sub",
	}
	privateValues = []string{
		"AccessToken", "CabToken", "DisplayName", "Email", "GameTag", "GoogleSub", "OwnerSub", "P1Tag", "P2Tag", "PlayerName", "Players",
		"RawTag", "RefreshToken", "RequestedBySub", "Tags", "UserSub", "displayName", "email", "gameTag", "googleSub", "rawTag", "sub",
		"userSub",
	}
	playerKeys    = []string{"player", "requested_by"}
	playerIDFuncs = []string{"playerLogID", "PlayerID"}
)

// privateValue returns the first private value that e would write, or "". Counting players, comparing
// them, and turning one into a log ID are fine.
func privateValue(e ast.Expr) (name string) {
	ast.Inspect(e, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if fn := lastName(n.Fun); fn == "len" || slices.Contains(playerIDFuncs, fn) {
				return false
			}
		case *ast.BinaryExpr:
			if n.Op != token.ADD {
				return false
			}
		case *ast.SelectorExpr:
			if slices.Contains(privateValues, n.Sel.Name) {
				name = n.Sel.Name
			}
			return name == ""
		case *ast.Ident:
			if slices.Contains(privateValues, n.Name) {
				name = n.Name
			}
		}
		return name == ""
	})
	return name
}

// logProblems returns what is wrong with the log lines in a Go file, by position.
func logProblems(file *ast.File) map[token.Pos]string {
	found := map[token.Pos]string{}
	check := func(key string, val ast.Expr) {
		call, _ := val.(*ast.CallExpr)
		switch {
		case slices.Contains(privateKeys, key):
			found[val.Pos()] = "logs " + strconv.Quote(key)
		case slices.Contains(playerKeys, key) && (call == nil || !slices.Contains(playerIDFuncs, lastName(call.Fun))):
			found[val.Pos()] = strconv.Quote(key) + " must be s.playerLogID(...)"
		case (key == "err" || key == "error") && call != nil && len(call.Args) == 0 && lastName(call.Fun) == "Error":
			found[val.Pos()] = "pass the error itself, not its text, or the diagnostic log loses the cause"
		default:
			if name := privateValue(val); name != "" {
				found[val.Pos()] = "logs " + name
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "slog" && slices.Contains(attrFuncs, sel.Sel.Name) && len(call.Args) == 2 {
			if key, ok := stringLit(call.Args[0]); ok {
				check(key, call.Args[1])
			}
			return true
		}
		first, ok := logMethods[sel.Sel.Name]
		if pkg, isIdent := sel.X.(*ast.Ident); !ok || isIdent && pkg.Name == "http" {
			return true
		}
		if first > 0 && len(call.Args) >= first {
			if name := privateValue(call.Args[first-1]); name != "" {
				found[call.Args[first-1].Pos()] = "logs " + name + " in its message"
			}
		}
		for i := first; i+1 < len(call.Args); i++ {
			if key, ok := stringLit(call.Args[i]); ok {
				check(key, call.Args[i+1])
				i++
			}
		}
		return true
	})
	return found
}

func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

// lastName returns c for a.b.c.
func lastName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

func TestLogsDoNotIdentifyPlayers(t *testing.T) {
	checked := 0
	for name, data := range repoFiles(t) {
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, data, parser.SkipObjectResolution)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for pos, problem := range logProblems(file) {
			t.Errorf("%s:%d: %s. See \"Logging\" in AGENTS.md.", name, fset.Position(pos).Line, problem)
		}
	}
	if checked < 40 {
		t.Fatalf("checked only %d Go files", checked)
	}
}

// The upload dialog has its own copies of what the server uses.
func TestUploadDialogMatchesTheServer(t *testing.T) {
	files := repoFiles(t)
	find := func(name, pattern string) string {
		m := regexp.MustCompile(pattern).FindSubmatch(files[name])
		if m == nil {
			t.Fatalf("%s has nothing like %s", name, pattern)
		}
		return string(m[1])
	}
	for what, c := range map[string]struct{ file, server, web string }{
		"default description": {"internal/cloudstore/types.go", `const DefaultVideoDescription = "(.*)"`, `const DEFAULT_VIDEO_DESCRIPTION = "(.*)";`},
		"title limit":         {"internal/cloudserver/server.go", `maxClipTitleRunes +=\s*(\d+)`, `const VIDEO_TITLE_MAX = (\d+);`},
	} {
		if server, web := find(c.file, c.server), find("web/src/lib/youtube.ts", c.web); server != web {
			t.Errorf("the server's %s is %q, but the website's is %q", what, server, web)
		}
	}
}

// The checks are only useful if they still catch the mistakes they were written for.
func TestTheChecksCatchMistakes(t *testing.T) {
	number := "80" + "31" // Split, so that this file passes its own check.
	for _, tag := range []string{"SOMEONE#", "someone #", "NOVA#", "8BALL#", "X#", "NO-VA#", "issue#"} {
		if len(realTags([]byte(`label: "`+tag+number+`"`))) != 1 {
			t.Errorf("a tag that looks real was allowed: %s", tag)
		}
	}
	for _, text := range []string{
		"ALICE#1234", "alice #9999", "NOVA #7410", "See PR #" + number, "issue #" + number, "https://example.com/page#" + number,
		"timeout: 30 # " + number + " ms", "color: #" + number,
	} {
		if len(realTags([]byte(text))) != 0 {
			t.Errorf("%q was refused", text)
		}
	}

	for code, want := range map[string]int{
		`if (!window.confirm("Delete?")) return;`:                                    1,
		`if (confirm("Delete?")) remove();`:                                          1,
		`alert("Saved");`:                                                            1,
		`const name = window.prompt("Name");`:                                        1,
		`const { confirm, dialog } = useConfirmDialog(); await confirm({ title });`:  0,
		`const confirm = useCallback(() => {}, []); confirm();`:                      0,
		`<button onClick={() => confirm("Sure?")} className="x" />`:                  1,
		`function Row({ confirm }: Props) { void confirm({}); }`:                     0,
		"// Never call alert().\n/* or window.confirm() */":                          0,
		"/* a\n */ alert(1)":                                                         1,
		`async function confirm() {}; void confirm();`:                               0,
		`setAlert("x"); showPrompt("y"); dialog.confirm(); // The alert (see below)`: 0,
	} {
		if got := len(popups([]byte(code))); got != want {
			t.Errorf("popups(%s) = %d, want %d", code, got, want)
		}
	}

	for line, bad := range map[string]bool{
		`log.Info("x", "user_sub", id)`:                                          true,
		`s.cfg.Logger.Warn("x", "cab_id", cab.ID, "who", u.GoogleSub)`:           true,
		`log.Info("x", "player", sub)`:                                           true,
		`log.Info("x", "title", claim.Title)`:                                    true,
		`log.With("email", e).Info("x")`:                                         true,
		`log.Info("x", slog.String("display_name", n))`:                          true,
		`log.Info("x", slog.Group("g", "sub", id))`:                              true,
		`log.Error("x", "err", err.Error())`:                                     true,
		`log.InfoContext(ctx, "x", "token", tok)`:                                true,
		`log.Info("x", "player", s.playerLogID(slug, u.GoogleSub))`:              false,
		`log.Error("x", "cab_id", cab.ID, "clip_id", id, "err", err)`:            false,
		`log.Info("x", "who", strings.TrimSpace(u.DisplayName))`:                 true,
		`log.Info("x", "who", fmt.Sprintf("%s", u.GoogleSub))`:                   true,
		`log.Warn("failed for " + u.DisplayName)`:                                true,
		`log.Info("x", "players", len(song.Players), "linked", p.GameTag != "")`: false,
		`http.Error(w, "token", http.StatusBadRequest)`:                          false,
		`log.Info("x", slog.Int("songs", 3), "path", "a/title", "n", 1)`:         false,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\nfunc f() { "+line+" }", 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := logProblems(file); (len(got) > 0) != bad {
			t.Errorf("%s: found %v", line, got)
		}
	}
}
