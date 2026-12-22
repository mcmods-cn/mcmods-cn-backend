package httpapi

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type userStatisticsDateQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type userStatisticsDateQueryStub struct {
	rows pgx.Rows
	err  error
}

func (query userStatisticsDateQueryStub) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return query.rows, query.err
}

type userStatisticsDateRowsStub struct {
	dates       []time.Time
	position    int
	terminalErr error
	closed      bool
}

func (rows *userStatisticsDateRowsStub) Close()                                       { rows.closed = true }
func (rows *userStatisticsDateRowsStub) Err() error                                   { return rows.terminalErr }
func (rows *userStatisticsDateRowsStub) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (rows *userStatisticsDateRowsStub) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (rows *userStatisticsDateRowsStub) Values() ([]any, error)                       { return nil, errors.New("unused") }
func (rows *userStatisticsDateRowsStub) RawValues() [][]byte                          { return nil }
func (rows *userStatisticsDateRowsStub) Conn() *pgx.Conn                              { return nil }
func (rows *userStatisticsDateRowsStub) Next() bool {
	if rows.position >= len(rows.dates) {
		rows.closed = true
		return false
	}
	rows.position++
	return true
}
func (rows *userStatisticsDateRowsStub) Scan(destinations ...any) error {
	*destinations[0].(*time.Time) = rows.dates[rows.position-1]
	return nil
}

type userStatisticsTotalsQueryStub struct{ row pgx.Row }

func (query userStatisticsTotalsQueryStub) QueryRow(context.Context, string, ...any) pgx.Row {
	return query.row
}

type userStatisticsTotalsRowStub struct {
	lastEditAt, lastCommentAt *time.Time
	err                       error
}

func (row userStatisticsTotalsRowStub) Scan(destinations ...any) error {
	if row.err != nil {
		return row.err
	}
	*destinations[0].(**time.Time) = row.lastEditAt
	*destinations[1].(**time.Time) = row.lastCommentAt
	return nil
}

func TestUserStatisticsReadsDoNotSilentlyReturnPartialFacts(t *testing.T) {
	raw, err := os.ReadFile("user_statistics_handlers.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	activityBody := goFunctionBody(t, source, "queryUserActivityStatistics")
	latestBody := goFunctionBody(t, source, "loadUserLatestActivityTimes")
	if strings.Contains(activityBody, "_ = s.db.QueryRow") {
		t.Fatal("latest activity timestamps still discard every totals query error")
	}
	for _, required := range []string{"errors.Is(err, pgx.ErrNoRows)", "return result, err"} {
		if !strings.Contains(activityBody+latestBody, required) {
			t.Fatalf("latest activity timestamp read is missing %q", required)
		}
	}
}

func TestUserStatisticsReadFailuresAreObservable(t *testing.T) {
	wantErr := errors.New("statistics stream interrupted")
	if result, e := readActivitySummary(t.Context(), userStatisticsTotalsQueryStub{row: userStatisticsTotalsRowStub{err: wantErr}}, 7, nil, time.Now()); !errors.Is(e, wantErr) || result.current != 0 || result.longest != 0 {
		t.Fatal("aggregate error hidden", e)
	}
	day := time.Date(2026, 8, 23, 0, 0, 0, 0, time.UTC)
	rows := &userStatisticsDateRowsStub{dates: []time.Time{day}, terminalErr: wantErr}
	if current, longest, err := loadUserActiveStreaks(context.Background(), userStatisticsDateQueryStub{rows: rows}, 7, day); !errors.Is(err, wantErr) || current != 0 || longest != 0 || !rows.closed {
		t.Fatalf("interrupted streak read=(%d,%d,%v,closed=%t), want zero/zero/%v/true", current, longest, err, rows.closed, wantErr)
	}

	if _, _, err := loadUserLatestActivityTimes(context.Background(), userStatisticsTotalsQueryStub{
		row: userStatisticsTotalsRowStub{err: wantErr},
	}, 7); !errors.Is(err, wantErr) {
		t.Fatalf("totals database failure=%v, want %v", err, wantErr)
	}
	lastEdit := day.Add(-time.Hour)
	lastComment := day.Add(-2 * time.Hour)
	gotEdit, gotComment, err := loadUserLatestActivityTimes(context.Background(), userStatisticsTotalsQueryStub{
		row: userStatisticsTotalsRowStub{lastEditAt: &lastEdit, lastCommentAt: &lastComment},
	}, 7)
	if err != nil || gotEdit == nil || !gotEdit.Equal(lastEdit) || gotComment == nil || !gotComment.Equal(lastComment) {
		t.Fatalf("totals success=(%v,%v,%v)", gotEdit, gotComment, err)
	}
	gotEdit, gotComment, err = loadUserLatestActivityTimes(context.Background(), userStatisticsTotalsQueryStub{
		row: userStatisticsTotalsRowStub{err: pgx.ErrNoRows},
	}, 7)
	if err != nil || gotEdit != nil || gotComment != nil {
		t.Fatalf("missing totals=(%v,%v,%v), want explicit empty success", gotEdit, gotComment, err)
	}
}

// Reference implementation for the SQL window function. The calendar
// integration test compares both implementations across UTC day boundaries.
func loadUserActiveStreaks(ctx context.Context, query userStatisticsDateQuerier, userID int64, now time.Time) (int, int, error) {
	rows, err := query.Query(ctx, `select stat_date from user_statistics_daily where user_id=$1 and action_count>0 order by stat_date`, userID)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	var previous time.Time
	run, longest := 0, 0
	for rows.Next() {
		var day time.Time
		if err = rows.Scan(&day); err != nil {
			return 0, 0, err
		}
		day = day.UTC().Truncate(24 * time.Hour)
		if day.Equal(previous) {
			continue
		}
		if day.Sub(previous) != 24*time.Hour {
			run = 0
		}
		run++
		longest = max(longest, run)
		previous = day
	}
	if err = rows.Err(); err != nil {
		return 0, 0, err
	}
	today := now.UTC().Truncate(24 * time.Hour)
	if previous.Equal(today) || previous.Equal(today.AddDate(0, 0, -1)) {
		return run, longest, nil
	}
	return 0, longest, nil
}
