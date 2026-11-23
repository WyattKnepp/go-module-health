package repo

import "testing"

func TestKnownHost(t *testing.T) {
	tests := []struct {
		path, url, subdir string
	}{
		{"github.com/pkg/errors", "https://github.com/pkg/errors", ""},
		{"github.com/aws/aws-sdk-go-v2/service/s3", "https://github.com/aws/aws-sdk-go-v2", "service/s3"},
		{"github.com/jackc/pgx/v5", "https://github.com/jackc/pgx", ""},
		{"github.com/a/b/sub/v3", "https://github.com/a/b", "sub"},
		{"golang.org/x/tools/gopls", "https://go.googlesource.com/tools", "gopls"},
		{"gitlab.com/group/proj", "https://gitlab.com/group/proj", ""},
		{"gopkg.in/yaml.v3", "https://github.com/go-yaml/yaml", ""},
		{"gopkg.in/natefinch/lumberjack.v2", "https://github.com/natefinch/lumberjack", ""},
	}
	for _, tt := range tests {
		m, ok := knownHost(tt.path)
		if !ok || m.Status != "mapped" {
			t.Errorf("%s: not mapped (%+v)", tt.path, m)
			continue
		}
		if m.URL != tt.url || m.Subdir != tt.subdir {
			t.Errorf("%s: got (%s, %q), want (%s, %q)", tt.path, m.URL, m.Subdir, tt.url, tt.subdir)
		}
	}
	if _, ok := knownHost("example.com/vanity/pkg"); ok {
		t.Error("vanity path should not match a known host")
	}
	if m, _ := knownHost("gitlab.com/group/sub/proj"); m.Note == "" {
		t.Error("nested gitlab path should be flagged as ambiguous")
	}
}
