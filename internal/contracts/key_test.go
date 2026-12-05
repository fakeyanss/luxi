package contracts

import "testing"

func TestValidateBucketName(t *testing.T) {
	valid := []string{"abc", "my-bucket", "a.b.c", "123", "x-1"}
	invalid := []string{"ab", "AB", "a_b", "-abc", "abc-", "a..b", "1.2.3.4", "with/slash", ""}
	for _, name := range valid {
		if err := ValidateBucketName(name); err != nil {
			t.Errorf("expected %q valid, got %v", name, err)
		}
	}
	for _, name := range invalid {
		if err := ValidateBucketName(name); err == nil {
			t.Errorf("expected %q invalid", name)
		}
	}
}

func TestParseKeyRoundTrip(t *testing.T) {
	tests := map[string]string{
		"path/to/file%20name.txt": "path/to/file name.txt",
		"a%2Bb":                   "a+b",
		"dir/":                    "dir/",
	}
	for escaped, want := range tests {
		got, err := ParseKey(escaped)
		if err != nil {
			t.Fatalf("ParseKey(%q): %v", escaped, err)
		}
		if got != want {
			t.Errorf("ParseKey(%q) = %q, want %q", escaped, got, want)
		}
	}
}

func TestParseKeyRejectsUnsafePaths(t *testing.T) {
	cases := []string{
		".luxi_meta/secret",
		"a/../b",
		"a//double",
		"%ZZ",
	}
	for _, escaped := range cases {
		if _, err := ParseKey(escaped); err == nil {
			t.Errorf("expected %q to be rejected", escaped)
		}
	}
}
