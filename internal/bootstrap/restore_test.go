package bootstrap

import (
	"os"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/platform"
)

// The restore runs restic from the image the backup Stacks use: a
// repository is read by the restic that wrote it.
func TestResticImage_SameAsTheBackupStacks(t *testing.T) {
	for _, svc := range FileBackupServices {
		data, err := os.ReadFile("../../platform/stacks/backup-" + svc + "/compose.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "image: "+ResticImage+"\n") {
			t.Errorf("backup-%s doesn't run %s", svc, ResticImage)
		}
	}
}

func TestBackupRepository(t *testing.T) {
	cases := []struct{ target, repo, share string }{
		{"s3:https://s3.example.com/bucket/urbex", "s3:https://s3.example.com/bucket/urbex", ""},
		{"share:nas/urbex/main", "/repo/urbex/main", BackupShareMount},
	}
	for _, c := range cases {
		cfg := &platform.Config{}
		cfg.Backups.Files.Target = c.target
		if got := BackupRepository(cfg); got != c.repo {
			t.Errorf("%s: repository %q, want %q", c.target, got, c.repo)
		}
		if got := BackupShareHostPath(cfg); got != c.share {
			t.Errorf("%s: share %q, want %q", c.target, got, c.share)
		}
	}
}
