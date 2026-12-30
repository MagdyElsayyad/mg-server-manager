package docker

import "testing"

func TestShortLivedJob(t *testing.T) {
	if !(Container{Labels: map[string]string{LabelJob: "db-backup"}}).ShortLived() {
		t.Error("a backup job counts as a service")
	}
	if (Container{Labels: map[string]string{"app": "x"}}).ShortLived() {
		t.Error("a service counts as a job")
	}
}
