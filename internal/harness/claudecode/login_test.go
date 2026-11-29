package claudecode

import "testing"

func TestCleanFindsTheSignInURL(t *testing.T) {
	raw := "\x1b[2K\x1b[1G\x1b[36mBrowser didn't open? Use the url below to sign in:\x1b[39m\r\n\r\n" +
		"\x1b]8;;https://claude.ai/oauth/authorize?code=true&client_id=abc&state=xyz\x07" +
		"https://claude.ai/oauth/authorize?code=true&client_id=abc&state=xyz\x1b]8;;\x07\r\n"
	url := signInURL.FindString(Clean(raw))
	if url != "https://claude.ai/oauth/authorize?code=true&client_id=abc&state=xyz" {
		t.Fatalf("found %q", url)
	}
}
