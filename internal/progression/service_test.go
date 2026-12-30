package progression

import (
	"testing"
	"time"

	"mcmods-cn-backend/internal/activity"
)

func TestLevelForExperienceInclusiveThresholds(t *testing.T) {
	for _, tc := range []struct {
		xp     int64
		levels []int64
		want   int
	}{
		{0, nil, 0},
		{0, []int64{10, 20}, 0},
		{0, []int64{0, 10, 30}, 1},
		{9, []int64{0, 10, 30}, 1},
		{10, []int64{0, 10, 30}, 2},
		{30, []int64{0, 10, 30}, 3},
		{31, []int64{0, 10, 30}, 3},
	} {
		if got := LevelForExperience(tc.xp, tc.levels); got != tc.want {
			t.Errorf("%d XP at %v: level %d, want %d", tc.xp, tc.levels, got, tc.want)
		}
	}
}

func TestMatchesTaskSupportsCatalogResources(t *testing.T) {
	event := activity.Event{
		ActionID:       activity.ActionEdit,
		ObjectTypeID:   activity.ObjectResource,
		ObjectPublicID: "abc123xyz",
	}
	condition := taskCondition{
		Action:         "edit",
		ObjectType:     "resource",
		ObjectPublicID: "abc123xyz",
		Metric:         "count",
		Target:         1,
	}
	if !matchesTask(condition, event) {
		t.Fatal("catalog resource activity should match the corresponding task")
	}
	condition.ObjectPublicID = "different"
	if matchesTask(condition, event) {
		t.Fatal("task constrained to another resource must not match")
	}
}

func TestMatchesTaskRejectsUnknownConditionCodes(t *testing.T) {
	event := activity.Event{ActionID: activity.ActionEdit, ObjectTypeID: activity.ObjectResource}
	for _, condition := range []taskCondition{
		{Action: "unknown", ObjectType: "resource", Metric: "count"},
		{Action: "edit", ObjectType: "unknown", Metric: "count"},
		{Action: "edit", ObjectType: "resource", Metric: "unknown"},
	} {
		if matchesTask(condition, event) {
			t.Fatalf("invalid task condition matched an activity: %#v", condition)
		}
	}
}

func TestPeriodKeyUsesUserTimezone(t *testing.T) {
	location := time.FixedZone("UTC+8", 8*60*60)
	timestamp := time.Date(2026, time.August, 2, 17, 30, 0, 0, time.UTC)
	if got := PeriodKey("daily", timestamp, location); got != "2026-08-03" {
		t.Fatalf("daily period key = %q, want 2026-08-03", got)
	}
	if got := PeriodKey("monthly", timestamp, location); got != "2026-08" {
		t.Fatalf("monthly period key = %q, want 2026-08", got)
	}
}

func TestBatchLocationsCacheDSTMidnightAndInvalidZones(t *testing.T) {
	locations := batchLocations{"": time.UTC}
	const zone = "America/New_York"
	ny := locations.resolve(zone)
	if ny == time.UTC || locations.resolve(zone) != ny {
		t.Fatal("valid location was not reused")
	}
	for _, tc := range []struct{ instant, day string }{
		{"2026-03-08T04:59:59Z", "2026-03-07"}, {"2026-03-08T05:00:00Z", "2026-03-08"},
		{"2026-03-09T03:59:59Z", "2026-03-08"}, {"2026-03-09T04:00:00Z", "2026-03-09"},
	} {
		stamp, err := time.Parse(time.RFC3339, tc.instant)
		if err != nil {
			t.Fatal(err)
		}
		if day := PeriodKey("daily", stamp, ny); day != tc.day {
			t.Errorf("%s: %s, want %s", tc.instant, day, tc.day)
		}
	}
	if locations.resolve("invalid/test-zone") != time.UTC || locations["invalid/test-zone"] != time.UTC || locations.resolve("") != time.UTC {
		t.Fatal("invalid or missing timezone did not retain UTC")
	}
}
