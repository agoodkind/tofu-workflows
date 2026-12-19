package terrakubequeue

import "testing"

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		file    string
		want    bool
	}{
		{
			name:    "single star and doublestar match two segments",
			pattern: "opentofu/*/**/cloudflare-token.json",
			file:    "opentofu/onepassword/connect/cloudflare-token.json",
			want:    true,
		},
		{
			name:    "single star and doublestar match deeper nesting",
			pattern: "opentofu/*/**/cloudflare-token.json",
			file:    "opentofu/a/b/c/cloudflare-token.json",
			want:    true,
		},
		{
			name:    "doublestar matches zero intermediate segments",
			pattern: "opentofu/*/**/cloudflare-token.json",
			file:    "opentofu/onepassword/cloudflare-token.json",
			want:    true,
		},
		{
			name:    "single star requires at least one segment before doublestar",
			pattern: "opentofu/*/**/cloudflare-token.json",
			file:    "opentofu/cloudflare-token.json",
			want:    false,
		},
		{
			name:    "unrelated file in matching directory does not match",
			pattern: "opentofu/*/**/cloudflare-token.json",
			file:    "opentofu/onepassword/connect/tunnel.tf",
			want:    false,
		},
		{
			name:    "different top-level directory does not match",
			pattern: "opentofu/*/**/cloudflare-token.json",
			file:    "other/onepassword/connect/cloudflare-token.json",
			want:    false,
		},
		{
			name:    "leading doublestar matches root file",
			pattern: "**/cloudflare-token.json",
			file:    "cloudflare-token.json",
			want:    true,
		},
		{
			name:    "leading doublestar matches nested file",
			pattern: "**/cloudflare-token.json",
			file:    "a/b/cloudflare-token.json",
			want:    true,
		},
		{
			name:    "trailing doublestar matches direct child",
			pattern: "opentofu/**",
			file:    "opentofu/main.tf",
			want:    true,
		},
		{
			name:    "trailing doublestar matches nested child",
			pattern: "opentofu/**",
			file:    "opentofu/a/b/main.tf",
			want:    true,
		},
		{
			name:    "trailing doublestar does not match bare directory name",
			pattern: "opentofu/**",
			file:    "opentofu",
			want:    false,
		},
		{
			name:    "single star matches within one segment",
			pattern: "opentofu/*.json",
			file:    "opentofu/token.json",
			want:    true,
		},
		{
			name:    "single star does not cross slash",
			pattern: "opentofu/*.json",
			file:    "opentofu/sub/token.json",
			want:    false,
		},
		{
			name:    "question mark matches single character",
			pattern: "opentofu/app-?.json",
			file:    "opentofu/app-1.json",
			want:    true,
		},
		{
			name:    "question mark does not match two characters",
			pattern: "opentofu/app-?.json",
			file:    "opentofu/app-12.json",
			want:    false,
		},
		{
			name:    "question mark does not cross slash",
			pattern: "opentofu/app-?.json",
			file:    "opentofu/app-/.json",
			want:    false,
		},
		{
			name:    "consecutive doublestars collapse cleanly",
			pattern: "opentofu/**/**/token.json",
			file:    "opentofu/token.json",
			want:    true,
		},
		{
			name:    "empty file never matches",
			pattern: "**",
			file:    "",
			want:    false,
		},
		{
			name:    "invalid bracket pattern returns false",
			pattern: "opentofu/[invalid",
			file:    "opentofu/a",
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				got := matchGlob(tc.pattern, tc.file)
				if got != tc.want {
					t.Fatalf("matchGlob(%q, %q) = %v, want %v", tc.pattern, tc.file, got, tc.want)
				}
			},
		)
	}
}

func TestAffectsSupportsGlobsAndPrefixes(t *testing.T) {
	inputs := []string{
		"opentofu/shared/cloudflare-tokens",
		"opentofu/*/**/cloudflare-token.json",
	}

	if !affects([]string{"opentofu/onepassword/connect/cloudflare-token.json"}, inputs) {
		t.Fatal("expected nested cloudflare-token.json to match glob input")
	}

	if !affects([]string{"opentofu/shared/cloudflare-tokens/tokens.tf"}, inputs) {
		t.Fatal("expected file in workspace root to match prefix input")
	}

	if affects([]string{"opentofu/onepassword/connect/tunnel.tf"}, inputs) {
		t.Fatal("expected unrelated .tf file not to match glob input")
	}

	if affects([]string{"opentofu/cloudflare-token.json"}, inputs) {
		t.Fatal("expected top-level opentofu/cloudflare-token.json not to match */**/ pattern")
	}
}
