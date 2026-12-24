package terminal

import "testing"

func TestPromptText(t *testing.T) {
	for name, c := range map[string]struct {
		screen, text string
		found        bool
	}{
		"empty prompt under history": {"\x1b[38;5;248m❯ \x1b[38;5;231man earlier message\x1b[39m\n● ok\n\x1b[39m❯\u00a0\n  ? for shortcuts", "", true},
		"unsent text":                {"❯ half a thought", "half a thought", true},
		"placeholder is dim":         {"❯ \x1b[2mTry \"fix lint errors\"\x1b[22m", "", true},
		"codex placeholder":          {"\x1b[1m›\x1b[22m \x1b[2mAsk Codex to do anything\x1b[0m", "", true},
		"a menu":                     {"Do you want to proceed?\n❯ 1. Yes\n  2. No", "1. Yes", true},
		"colour 2 is not dim":        {"❯ \x1b[38;5;2mgreen text\x1b[39m", "green text", true},
		"no prompt":                  {"building…", "", false},
	} {
		text, found := promptText(c.screen)
		if text != c.text || found != c.found {
			t.Errorf("%s: got %q, %v", name, text, found)
		}
	}
}
