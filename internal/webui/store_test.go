package webui

import "testing"

func TestWebQueueRejectsUnsupportedSchema(t *testing.T) {
	for _, tc := range []struct {
		name, mutation, reason string
	}{
		{
			name: "future version",
			mutation: `INSERT INTO schema_migrations (version, name, applied_at, checksum)
				VALUES (2, 'next jobs schema', 0, 'future')`,
			reason: "migration version 2",
		},
		{
			name:     "edited checksum",
			mutation: "UPDATE schema_migrations SET checksum = 'edited' WHERE version = 1",
			reason:   "checksum mismatch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := testOptions(t)
			opts.Clock = utcClock{}
			jobs, err := openJobStore(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := jobs.db.ExecContext(t.Context(), tc.mutation); err != nil {
				_ = jobs.db.Close()
				t.Fatal(err)
			}
			if err := jobs.db.Close(); err != nil {
				t.Fatal(err)
			}
			assertStartupRejected(t, opts, tc.reason)
		})
	}
}
