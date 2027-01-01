package serverconfig

import (
	"context"
	"strings"
	"testing"
)

func TestServerYAMLTasksParseSerializeAndStrictValues(t *testing.T) {
	old := "version: 1\ndefaults:\n  project:\n    approvals: 1\n"
	parsed, _, err := parseServerYAML([]byte(old))
	if err != nil {
		t.Fatalf("parse old file: %v", err)
	}
	if parsed.Tasks.Backup.Every != "never" || parsed.Tasks.Backup.At != DefaultTaskBackupAt || parsed.Tasks.Backup.Keep != DefaultTaskBackupKeep ||
		parsed.Tasks.CheckFiles.At != DefaultTaskCheckFilesAt || parsed.Tasks.ClearNotifications.At != DefaultTaskClearNotifAt {
		t.Fatalf("old file tasks = %+v", parsed.Tasks)
	}
	full := "version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  backup:\n    every: day\n    at: \"01:15\"\n    keep: 3\n  check_files:\n    every: sunday\n    at: \"05:45\"\n  clear_notifications:\n    every: day\n    at: \"23:59\"\n"
	parsed, _, err = parseServerYAML([]byte(full))
	if err != nil {
		t.Fatalf("parse full tasks: %v", err)
	}
	if parsed.Tasks.Backup != (TaskSchedule{Every: "day", At: "01:15", Keep: 3}) ||
		parsed.Tasks.CheckFiles != (TaskSchedule{Every: "sunday", At: "05:45"}) ||
		parsed.Tasks.ClearNotifications != (TaskSchedule{Every: "day", At: "23:59"}) {
		t.Fatalf("full tasks = %+v", parsed.Tasks)
	}
	serialized, err := serializeServerYAML(parsed, "")
	if err != nil {
		t.Fatalf("serialize tasks: %v", err)
	}
	text := string(serialized)
	for _, want := range []string{"tasks:", "backup:", "every: day", "at: \"01:15\"", "keep: 3", "check_files:", "clear_notifications:"} {
		if !strings.Contains(text, want) {
			t.Fatalf("serialized missing %q: %s", want, text)
		}
	}
	reparsed, _, err := parseServerYAML(serialized)
	if err != nil || reparsed.Tasks != parsed.Tasks {
		t.Fatalf("reparse tasks = %+v err=%v", reparsed.Tasks, err)
	}
	invalid := []string{
		"version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  backup:\n    every: hour\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  backup:\n    at: \"24:00\"\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  backup:\n    at: \"2:30\"\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  backup:\n    at: \"+1:00\"\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  backup:\n    at: \"01:0a\"\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  backup:\n    keep: 0\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  backup:\n    keep: 31\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  backup:\n    keep: 1.5\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  check_files:\n    keep: 7\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\ntasks:\n  recovery:\n    every: day\n",
	}
	for _, content := range invalid {
		if _, _, err := parseServerYAML([]byte(content)); err == nil {
			t.Fatalf("invalid tasks accepted: %q", content)
		}
	}

	ctx := context.Background()
	manager := Load(ctx, t.TempDir(), discardLogger())
	base := BuiltinSettings()
	base.Company = &Company{Name: "Acme", TimeZone: "Europe/Berlin"}
	if _, err := manager.UpdateSettings(ctx, testActor(), nil, base); err != nil {
		t.Fatalf("save base settings: %v", err)
	}
	tasks := manager.Settings().Tasks
	tasks.Backup = TaskSchedule{Every: "sunday", At: "02:30", Keep: 4}
	result, err := manager.UpdateTasks(ctx, testActor(), tasks)
	if err != nil || !result.Changed {
		t.Fatalf("UpdateTasks = %+v err=%v", result, err)
	}
	if _, ok := result.Changes["tasks.backup.every"]; !ok {
		t.Fatalf("task diff missing backup every: %+v", result.Changes)
	}
	if result.Snapshot.Settings.Company == nil || result.Snapshot.Settings.Company.Name != "Acme" {
		t.Fatalf("UpdateTasks changed company settings: %+v", result.Snapshot.Settings)
	}
	same, err := manager.UpdateTasks(ctx, testActor(), tasks)
	if err != nil || same.Changed {
		t.Fatalf("same UpdateTasks = %+v err=%v", same, err)
	}

	// The settings request preserves the tasks found inside the lock, even if
	// the passed settings carry older task values.
	currentTasks := manager.Settings().Tasks
	currentTasks.Backup = TaskSchedule{Every: "day", At: "01:11", Keep: 3}
	if _, err := manager.UpdateTasks(ctx, testActor(), currentTasks); err != nil {
		t.Fatalf("set backup task: %v", err)
	}
	stale := BuiltinSettings()
	stale.Company = &Company{Name: "Acme", TimeZone: "Europe/Berlin"}
	stale.Defaults.Project.Approvals = 2
	preserved, err := manager.UpdateSettings(ctx, testActor(), manager.Snapshot().Revision, stale)
	if err != nil {
		t.Fatalf("UpdateSettings with stale tasks: %v", err)
	}
	if preserved.Snapshot.Settings.Tasks.Backup.Every != "day" || preserved.Snapshot.Settings.Tasks.Backup.At != "01:11" ||
		preserved.Snapshot.Settings.Tasks.Backup.Keep != 3 {
		t.Fatalf("UpdateSettings lost current tasks: %+v", preserved.Snapshot.Settings.Tasks)
	}

	// Two concurrent task schedule changes must both persist.
	barrier := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-barrier
		_, err := manager.UpdateTaskSchedule(ctx, testActor(), "backup", TaskSchedule{Every: "sunday", At: "04:44", Keep: 6})
		errs <- err
	}()
	go func() {
		<-barrier
		_, err := manager.UpdateTaskSchedule(ctx, testActor(), "check_files", TaskSchedule{Every: "day", At: "05:55"})
		errs <- err
	}()
	close(barrier)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent UpdateTaskSchedule: %v", err)
		}
	}
	finalTasks := manager.Settings().Tasks
	if finalTasks.Backup != (TaskSchedule{Every: "sunday", At: "04:44", Keep: 6}) ||
		finalTasks.CheckFiles != (TaskSchedule{Every: "day", At: "05:55"}) {
		t.Fatalf("concurrent schedule updates lost one: %+v", finalTasks)
	}
}

func TestParseTaskAtDigitsOnly(t *testing.T) {
	if h, m, ok := ParseTaskAt("02:30"); !ok || h != 2 || m != 30 {
		t.Fatalf("ParseTaskAt valid = %d %d %v", h, m, ok)
	}
	for _, bad := range []string{"+1:00", "-1:00", " 1:00", "1:00", "24:00", "01:60", "01:0a", "1:0"} {
		if _, _, ok := ParseTaskAt(bad); ok {
			t.Fatalf("ParseTaskAt accepted %q", bad)
		}
	}
}
