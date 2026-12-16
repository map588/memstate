package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The memstate-merge skill tells an agent the shape of "merge --json" and
// of "merge --answers", and the messages that it must stop on. This test
// holds the skill to the code: a field or a message that changes here
// fails it.
func TestMergeSkillAgreesWithTheInterface(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "client", "skill-merge", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```json\n(.*?)```").FindAllSubmatch(data, -1)
	if len(blocks) != 2 {
		t.Fatalf("SKILL.md has %d json blocks, want the plan and the answers", len(blocks))
	}
	strict := func(b []byte, v any) {
		t.Helper()
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			t.Fatalf("%v in\n%s", err, b)
		}
	}
	var plan mergePlan
	strict(blocks[0][1], &plan)
	if len(plan.Conflicts) == 0 || len(plan.Conflicts[0].Options) < 2 {
		t.Fatalf("the plan example has no conflict with two options: %+v", plan)
	}
	var answers mergeAnswers
	strict(blocks[1][1], &answers)
	if len(answers.Answers) != 3 {
		t.Fatalf("want one example of take, content and delete: %+v", answers)
	}
	for _, a := range answers.Answers {
		if _, err := (mergeConflict{}).resolution(a, 0); err != nil && strings.Contains(err.Error(), "exactly one") {
			t.Errorf("the example answer for %s: %v", a.Keypath, err)
		}
	}

	// Each message that the skill quotes is in the code that prints it.
	// A phrase is written as it is in the Go source.
	var src strings.Builder
	for _, name := range []string{"merge.go", "memdir_cli.go", "memcrypt.go", "join.go"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(b)
	}
	for _, phrase := range []string{
		"names no key", "names the key", "repo-key --set", "init --hooks --project", `run \"memstate init\"`,
		"the conflict changed after the question", "not a conflict now", "memory directories are off",
	} {
		if !strings.Contains(src.String(), phrase) {
			t.Errorf("the skill quotes %q, and no message of the code holds it", phrase)
		}
		if !strings.Contains(string(data), strings.ReplaceAll(phrase, `\"`, `"`)) {
			t.Errorf("SKILL.md does not quote %q", phrase)
		}
	}
}
