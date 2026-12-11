package native

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// piSkillHintForDescription writes a SKILL.md with the given frontmatter body
// and returns the hint piSkillHintFromMarkdown derives from it.
func piSkillHintForDescription(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "SKILL.md")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return piSkillHintFromMarkdown(path)
}

func TestPiSkillHintKeepsFirstSentenceRouting(t *testing.T) {
	// The canvas skill routes by its first sentence; a word cut turned it
	// into an image-drawing hint.
	description := "Draft content that will be sent to a recipient, such as an email body or message, before it is shared. Use for writing outbound text."
	hint := piSkillHintForDescription(t, "---\nname: canvas\ndescription: "+description+"\n---\n")
	// The trailing-punctuation trim drops the sentence's final period.
	want := "Draft content that will be sent to a recipient, such as an email body or message, before it is shared"
	if hint != want {
		t.Fatalf("hint = %q, want %q", hint, want)
	}
}

func TestPiSkillHintCapsLongSentenceAtWordBoundary(t *testing.T) {
	// No sentence end and longer than the cap: the hint stops at the last
	// whitespace inside the cap, never mid-word.
	word := "alpha"
	description := strings.TrimSpace(strings.Repeat(word+" ", 60))
	hint := piSkillHintForDescription(t, "---\nname: long\ndescription: "+description+"\n---\n")
	if n := utf8.RuneCountInString(hint); n > piSkillHintMaxRunes {
		t.Fatalf("hint rune count = %d, want <= %d", n, piSkillHintMaxRunes)
	}
	for _, token := range strings.Fields(hint) {
		if token != word {
			t.Fatalf("hint split a word: %q", hint)
		}
	}
	if !strings.HasPrefix(description, hint) {
		t.Fatalf("hint %q is not a prefix of the description", hint)
	}
}

func TestPiSkillHintHardCutsUnbrokenToken(t *testing.T) {
	// A single token with no whitespace boundary is hard-cut at the cap.
	description := strings.Repeat("x", piSkillHintMaxRunes+40)
	hint := piSkillHintForDescription(t, "---\nname: token\ndescription: "+description+"\n---\n")
	if hint != description[:piSkillHintMaxRunes] {
		t.Fatalf("hint = %d runes, want the first %d runes", utf8.RuneCountInString(hint), piSkillHintMaxRunes)
	}
}

func TestPiSkillHintEmptyOrInvalidFrontmatterIsEmpty(t *testing.T) {
	for name, content := range map[string]string{
		"missing frontmatter":  "# Just a heading\n",
		"empty description":    "---\nname: empty\ndescription: \"   \"\n---\n",
		"invalid yaml":         "---\nname: bad\ndescription: [unclosed\n---\n",
		"unterminated front":   "---\nname: open\ndescription: text\n",
		"invalid utf8 in meta": "---\nname: bytes\ndescription: \"\xff\"\n---\n",
	} {
		if hint := piSkillHintForDescription(t, content); hint != "" {
			t.Fatalf("%s: hint = %q, want empty", name, hint)
		}
	}
}

func TestPiSkillHintKeepsAbbreviationInsideSentence(t *testing.T) {
	// "e.g." is followed by a lowercase word, so it does not end the sentence;
	// the first real sentence end is the period after "docs".
	description := "Use for X, e.g. docs. Other."
	hint := piSkillHintForDescription(t, "---\nname: abbrev\ndescription: "+description+"\n---\n")
	want := "Use for X, e.g. docs"
	if hint != want {
		t.Fatalf("hint = %q, want %q", hint, want)
	}
}

func TestPiFirstSentenceEndRules(t *testing.T) {
	cases := map[string]string{
		"First one. Second one.":       "First one.",
		"Use for X, e.g. docs. Other.": "Use for X, e.g. docs.",
		"Ready! 2 items follow.":       "Ready!",
		"Ends at the period.":          "Ends at the period.",
		"no terminator here":           "no terminator here",
		"Glued.Words stay put.":        "Glued.Words stay put.",
	}
	for input, want := range cases {
		if got := piFirstSentence(input); got != want {
			t.Errorf("piFirstSentence(%q) = %q, want %q", input, got, want)
		}
	}
}
