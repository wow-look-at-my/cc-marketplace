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
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// maxSiblings caps one suggestion.
	maxSiblings = 3

	// surveyTime bounds how long a write waits for the survey.
	surveyTime = 1500 * time.Millisecond

	// maxSurveyFile leaves out a generated or vendored file, which resembles everything.
	maxSurveyFile = 512 << 10

	// minWords is the fewest distinct words a new file needs to be compared at all.
	minWords = 12

	// minHeld is the divisor for the fewest words of the new file a sibling holds.
	minHeld = 4

	// minCoverage is the least share of the new file's weight a sibling holds.
	minCoverage = 0.3
)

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

// candidate is a file of the repository, and which words of the new file it holds.
type candidate struct {
	path string
	size int64
	has  []bool
	read bool
}

// isNewFile reports whether nothing is at path yet.
func isNewFile(path string) bool {
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}

// survey ranks the files with the new file's extension by what they share
// with its content. It leaves out the new file's own directory, because the
// author chose that place and knows it. It stops reading at deadline.
func survey(path, content string, deadline time.Time) (surveyResult, error) {
	var res surveyResult
	ext := filepath.Ext(path)
	query := map[string]int{}
	eachWord([]byte(content), func(w []byte) {
		if _, ok := query[string(w)]; !ok {
			query[string(w)] = len(query)
		}
	})
	if ext == "" || len(query) < minWords {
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

	var files []*candidate
	for _, rel := range strings.Split(listed, "\x00") {
		if rel == "" || filepath.Dir(rel) == filepath.Dir(newRel) || isTestFile(rel) != isTestFile(newRel) {
			continue
		}
		st, err := os.Lstat(filepath.Join(res.root, rel))
		if err != nil || !st.Mode().IsRegular() || st.Size() > maxSurveyFile {
			continue
		}
		files = append(files, &candidate{path: rel, size: st.Size()})
	}
	readAll(res.root, files, query, deadline)
	var done []*candidate
	for _, f := range files {
		if f.read {
			done = append(done, f)
		}
	}
	res.unread = len(files) - len(done)
	res.siblings = rank(done, len(query))
	return res, nil
}

// readAll notes which words of query each file holds.
func readAll(root string, files []*candidate, query map[string]int, deadline time.Time) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				i := int(next.Add(1)) - 1
				if i >= len(files) {
					return
				}
				f := files[i]
				data, err := os.ReadFile(filepath.Join(root, f.path))
				if err != nil {
					continue
				}
				f.has = make([]bool, len(query))
				eachWord(data, func(w []byte) {
					if at, ok := query[string(w)]; ok {
						f.has[at] = true
					}
				})
				f.read = true
			}
		}()
	}
	wg.Wait()
}

// rank orders files by the share of the new file's words they hold. A rare
// word weighs more, and a file longer than average is discounted, because a
// long file holds every word.
func rank(files []*candidate, words int) []Sibling {
	if len(files) == 0 {
		return nil
	}
	holders := make([]int, words)
	total := 0.0
	for _, f := range files {
		total += float64(f.size)
		for w, has := range f.has {
			if has {
				holders[w]++
			}
		}
	}
	weights := make([]float64, words)
	all := 0.0
	for w, n := range holders {
		if n > 0 {
			rarity := math.Log(1 + float64(len(files))/float64(n))
			weights[w] = rarity * rarity
			all += weights[w]
		}
	}
	average := total / float64(len(files))
	var out []Sibling
	for _, f := range files {
		shared := 0.0
		held := 0
		for w, has := range f.has {
			if has {
				shared += weights[w]
				held++
			}
		}
		if held*minHeld < words || shared < minCoverage*all {
			continue
		}
		out = append(out, Sibling{Path: f.path, Score: shared / all / (0.5 + 0.5*float64(f.size)/average)})
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
	return out
}

// eachWord calls visit with each word of text in lower case.
func eachWord(text []byte, visit func([]byte)) {
	const shortest = 3
	buf := make([]byte, 0, 64)
	flush := func() {
		if len(buf) >= shortest {
			visit(buf)
		}
		buf = buf[:0]
	}
	lower := false
	for _, c := range text {
		switch {
		case 'a' <= c && c <= 'z':
			buf = append(buf, c)
			lower = true
		case 'A' <= c && c <= 'Z':
			if lower {
				flush()
			}
			buf = append(buf, c-'A'+'a')
			lower = false
		case '0' <= c && c <= '9' && len(buf) > 0:
			buf = append(buf, c)
			lower = true
		default:
			flush()
			lower = false
		}
	}
	flush()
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
