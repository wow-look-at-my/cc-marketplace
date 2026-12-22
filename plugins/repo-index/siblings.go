// siblings.go finds the files of a repository that a new file resembles.

package main

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/wow-look-at-my/go-containers/set"
)

// maxSiblings caps one suggestion.
const maxSiblings = 3

// maxSurvey bounds the bytes one survey reads, so a hook stays fast in a large repository.
const maxSurvey = 64 << 20

// maxSurveyFile leaves out a generated or vendored file, which resembles everything.
const maxSurveyFile = 512 << 10

// minResemblance is the cosine similarity below which a file is not worth naming.
const minResemblance = 0.12

// Sibling is a file that resembles the new one.
type Sibling struct {
	Path  string
	Score float64
}

// surveyResult says what a survey found and what it left unread.
type surveyResult struct {
	siblings []Sibling
	root     string
	unread   int
}

// isNewFile reports whether nothing is at path yet.
func isNewFile(path string) bool {
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}

// survey ranks the files with the new file's extension by what they share
// with its content. It leaves out the new file's own directory, because the
// author chose that place and knows it.
func survey(path, content string) (surveyResult, error) {
	var res surveyResult
	ext := filepath.Ext(path)
	if ext == "" {
		return res, nil
	}
	dir := filepath.Dir(path)
	// The Write makes the directories that are missing.
	for isNewFile(dir) && dir != filepath.Dir(dir) {
		dir = filepath.Dir(dir)
	}
	root, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		// A file outside a repository has no siblings.
		return res, nil
	}
	res.root = strings.TrimSpace(root)
	listed, err := git(res.root, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*"+ext)
	if err != nil {
		return res, err
	}
	// git answers with symlinks resolved, so the new path is read the same way.
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return res, err
	}
	below, err := filepath.Rel(dir, path)
	if err != nil {
		return res, err
	}
	newRel, err := filepath.Rel(res.root, filepath.Join(resolved, below))
	if err != nil {
		return res, err
	}

	var paths []string
	var docs []set.Set[string]
	read := 0
	for _, rel := range strings.Split(listed, "\x00") {
		full := filepath.Join(res.root, rel)
		if rel == "" || filepath.Dir(rel) == filepath.Dir(newRel) || isTestFile(rel) != isTestFile(newRel) {
			continue
		}
		st, err := os.Lstat(full)
		if err != nil || !st.Mode().IsRegular() || st.Size() > maxSurveyFile {
			continue
		}
		if read+int(st.Size()) > maxSurvey {
			res.unread++
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			if os.IsNotExist(err) || os.IsPermission(err) {
				res.unread++
				continue
			}
			return res, err
		}
		read += len(data)
		paths = append(paths, rel)
		docs = append(docs, contentWords(string(data)))
	}
	res.siblings = resembling(contentWords(content), paths, docs)
	return res, nil
}

// resembling scores each document by the cosine of its rare words with the
// query's. A word most files hold says nothing about any of them.
func resembling(query set.Set[string], paths []string, docs []set.Set[string]) []Sibling {
	freq := map[string]int{}
	for _, d := range docs {
		for w := range d.All() {
			freq[w]++
		}
	}
	weight := func(w string) float64 {
		rarity := math.Log(1 + float64(len(docs))/float64(freq[w]))
		return rarity * rarity
	}
	length := func(words set.Set[string]) float64 {
		sum := 0.0
		for w := range words.All() {
			if freq[w] > 0 {
				sum += weight(w)
			}
		}
		return math.Sqrt(sum)
	}
	queryLength := length(query)
	var out []Sibling
	for i, d := range docs {
		shared := 0.0
		for w := range d.All() {
			if query.Contains(w) {
				shared += weight(w)
			}
		}
		if shared == 0 {
			continue
		}
		if score := shared / (queryLength * length(d)); score >= minResemblance {
			out = append(out, Sibling{Path: paths[i], Score: score})
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
	return out
}

var camelHump = regexp.MustCompile(`([a-z0-9])([A-Z])`)

func contentWords(text string) set.Set[string] {
	return set.Of(word.FindAllString(strings.ToLower(camelHump.ReplaceAllString(text, "$1 $2")), -1)...)
}

var testFile = regexp.MustCompile(`(_test\.|\.test\.|_tests\.|(^|/)(testdata|tests?|fixtures)/)`)

func isTestFile(path string) bool { return testFile.MatchString(filepath.ToSlash(path)) }

func git(dir string, args ...string) (string, error) {
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// renderSiblings writes the block that goes beside the tool result.
func renderSiblings(path string, siblings []Sibling) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are creating %s. These files elsewhere in this repository look most like it. ", path)
	b.WriteString("Read the closest one now. If it already does this job, extend it and drop the new file.\n")
	for _, s := range siblings {
		fmt.Fprintf(&b, "\n- %s", s.Path)
	}
	return b.String()
}
