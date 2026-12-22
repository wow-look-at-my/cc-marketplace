package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	permissionTable = `<rules><!-- which command a session may run --><rule name="gh"><rule name="checks" denyWithMessage="refused"/></rule></rules>`
	proseTable      = `<words><!-- plain English for a sentence --><verb name="utilize" plain="use"/></words>`
	jqTable         = `<grep><!-- reads JSON --><flag short="i" effect="ignore-case"/></grep>`
	// commandTable does the job of permissionTable a second time.
	commandTable = `<commands><!-- which command becomes another command --><rewrite from="gh pr checks"/><deny rule="refused" message="session"/></commands>`
)

func repoWith(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, exec.Command("git", "init", "-q", root).Run())
	for name, body := range files {
		full := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}
	return root
}

func writing(t *testing.T, path, content, session string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"hook_event_name": "PreToolUse",
		"session_id":      session,
		"tool_name":       "Write",
		"tool_input":      map[string]string{"file_path": path, "content": content},
	})
	require.NoError(t, err)
	return string(data)
}

func suggested(t *testing.T, e env, payload string) string {
	t.Helper()
	var out strings.Builder
	e.stdout = &out
	require.Equal(t, 0, run(strings.NewReader(payload), e))
	return contextOf(t, out.String())
}

func TestANewFileNamesTheFileThatDoesItsJob(t *testing.T) {
	e, _, errOut := testEnv(t)
	root := repoWith(t, map[string]string{
		"allow/rules.xml": permissionTable,
		"ste/words.xml":   proseTable,
		"clean/grep.xml":  jqTable,
	})
	ctx := suggested(t, e, writing(t, filepath.Join(root, "clean/commands.xml"), commandTable, "s1"))
	first := strings.SplitN(ctx, "\n- ", 3)
	require.Greater(t, len(first), 1, ctx)
	assert.Equal(t, "allow/rules.xml", strings.TrimSpace(first[1]))
	assert.NotContains(t, ctx, "clean/grep.xml", "the author knows the new file's own directory")
	assert.Empty(t, errOut.String())
}

func TestTheOnlyFileOfItsTypeIsNamed(t *testing.T) {
	e, _, _ := testEnv(t)
	root := repoWith(t, map[string]string{"allow/rules.xml": permissionTable})
	ctx := suggested(t, e, writing(t, filepath.Join(root, "made/up/commands.xml"), commandTable, "s1"))
	assert.Contains(t, ctx, "allow/rules.xml")
}

func TestAFileIsNamedOncePerSession(t *testing.T) {
	e, _, _ := testEnv(t)
	root := repoWith(t, map[string]string{"allow/rules.xml": permissionTable})
	first := writing(t, filepath.Join(root, "a/one.xml"), commandTable, "s1")
	assert.NotEmpty(t, suggested(t, e, first))
	assert.Empty(t, suggested(t, e, writing(t, filepath.Join(root, "a/two.xml"), commandTable, "s1")))
	assert.NotEmpty(t, suggested(t, e, writing(t, filepath.Join(root, "a/two.xml"), commandTable, "s2")))
}

func TestNothingIsSaidWhenThereIsNothingToSay(t *testing.T) {
	e, _, errOut := testEnv(t)
	root := repoWith(t, map[string]string{
		"allow/rules.xml":      permissionTable,
		"allow/rules_test.xml": permissionTable,
		"other/notes.md":       permissionTable,
	})
	for name, payload := range map[string]string{
		"an existing file":          writing(t, filepath.Join(root, "allow/rules.xml"), commandTable, "s"),
		"a type the repo lacks":     writing(t, filepath.Join(root, "x/new.toml"), commandTable, "s"),
		"a file with no extension":  writing(t, filepath.Join(root, "x/LICENSE"), commandTable, "s"),
		"an unrelated file":         writing(t, filepath.Join(root, "x/new.xml"), "<zebra/>", "s"),
		"a file outside every repo": writing(t, filepath.Join(t.TempDir(), "new.xml"), commandTable, "s"),
		"another tool":              strings.Replace(writing(t, filepath.Join(root, "x/new.xml"), commandTable, "s"), `"Write"`, `"Read"`, 1),
	} {
		assert.Empty(t, suggested(t, e, payload), name)
	}
	assert.Empty(t, errOut.String())
}

func TestASurveyStopsAtItsDeadlineAndSaysWhatItLeft(t *testing.T) {
	root := repoWith(t, map[string]string{"allow/rules.xml": permissionTable, "ste/words.xml": proseTable})
	res, err := survey(filepath.Join(root, "a/one.xml"), commandTable, time.Now().Add(-time.Second))
	require.NoError(t, err)
	assert.Empty(t, res.siblings)
	assert.Equal(t, 2, res.unread)
}

func TestWordsAreReadInLowerCaseAndByTheirParts(t *testing.T) {
	var got []string
	eachWord([]byte(`denyWithMessage="x" HTTPServer v4p1_flash ab`), func(w []byte) { got = append(got, string(w)) })
	assert.Equal(t, []string{"deny", "with", "message", "httpserver", "v4p1", "flash"}, got)
}

func TestATestIsComparedWithTestsOnly(t *testing.T) {
	e, _, _ := testEnv(t)
	root := repoWith(t, map[string]string{
		"allow/rules.xml":      permissionTable,
		"allow/rules_test.xml": permissionTable,
	})
	ctx := suggested(t, e, writing(t, filepath.Join(root, "x/commands_test.xml"), commandTable, "s"))
	assert.Contains(t, ctx, "allow/rules_test.xml")
	assert.NotContains(t, ctx, "allow/rules.xml")
}
