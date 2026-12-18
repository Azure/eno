package symphony

import (
	"maps"
	"testing"
	"time"

	apiv1 "github.com/Azure/eno/api/v1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSymphonyOwnsDisableReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		annotations map[string]string
		owns        bool
	}{
		{"no annotations", nil, false},
		{"unrelated annotation", map[string]string{"other": "value"}, false},
		{"disabled", map[string]string{disableReconciliationKey: "true"}, true},
		{"explicitly enabled", map[string]string{disableReconciliationKey: "false"}, true},
		{"explicit expiry", map[string]string{disableReconciliationUntilKey: "2026-12-23T12:00:00Z"}, true},
		{"prune disable", map[string]string{disableReconciliationKey: ""}, true},
		{"prune expiry", map[string]string{disableReconciliationUntilKey: ""}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &apiv1.Variation{Annotations: tc.annotations}
			assert.Equal(t, tc.owns, symphonyOwnsDisableReconciliation(v))
		})
	}
}

func TestUpdateDisableReconciliation(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	yesterday := now.Add(-24 * time.Hour)
	tomorrow := now.Add(24 * time.Hour)
	week := 7 * 24 * time.Hour

	disabled := func(firstObserved, until time.Time) *apiv1.DisableReconciliationStatus {
		status := &apiv1.DisableReconciliationStatus{
			Disabled:                               true,
			DisableReconciliationFirstObservedTime: metav1.NewTime(firstObserved),
		}
		if !until.IsZero() {
			status.DisableUntil = &metav1.Time{Time: until}
		}
		return status
	}
	withExpiry := func(value string) map[string]string {
		return map[string]string{disableReconciliationKey: "true", disableReconciliationUntilKey: value}
	}

	for _, tc := range []struct {
		name            string
		annotations     map[string]string
		existing        *apiv1.DisableReconciliationStatus
		wantStatus      *apiv1.DisableReconciliationStatus
		wantAnnotations map[string]string // nil means unchanged
	}{
		{
			name:            "first observation defaults to seven days",
			annotations:     map[string]string{disableReconciliationKey: "true"},
			wantStatus:      disabled(now, now.Add(week)),
			wantAnnotations: withExpiry("2026-12-23T12:00:00Z"),
		},
		{
			name:            "missing expiry uses the original observation time",
			annotations:     map[string]string{disableReconciliationKey: "true"},
			existing:        disabled(yesterday, time.Time{}),
			wantStatus:      disabled(yesterday, yesterday.Add(week)),
			wantAnnotations: withExpiry("2026-12-22T12:00:00Z"),
		},
		{
			name:        "restore missing status without resetting the explicit expiry",
			annotations: withExpiry(tomorrow.Format(time.RFC3339)),
			wantStatus:  disabled(now, tomorrow),
		},
		{
			name:        "extension beyond seven days preserves first observation",
			annotations: withExpiry("2026-12-30T12:00:00Z"),
			existing:    disabled(yesterday, tomorrow),
			wantStatus:  disabled(yesterday, now.Add(2*week)),
		},
		{
			name:        "repeated reconciliation does not extend the deadline",
			annotations: withExpiry("2026-12-22T12:00:00Z"),
			existing:    disabled(yesterday, yesterday.Add(week)),
			wantStatus:  disabled(yesterday, yesterday.Add(week)),
		},
		{
			name:            "expired",
			annotations:     withExpiry(yesterday.Format(time.RFC3339)),
			wantAnnotations: map[string]string{},
		},
		{
			name:            "expires exactly at the deadline",
			annotations:     withExpiry(now.Format(time.RFC3339)),
			existing:        disabled(yesterday, now),
			wantAnnotations: map[string]string{},
		},
		{
			name:        "invalid extension never resumes an old disable",
			annotations: withExpiry("not-a-timestamp"),
			existing:    disabled(now.Add(-2*week), yesterday),
			wantStatus:  disabled(now.Add(-2*week), time.Time{}),
		},
		{
			name:        "empty expiry is invalid rather than missing",
			annotations: withExpiry(""),
			wantStatus:  disabled(now, time.Time{}),
		},
		{
			name:            "manual enable removes leftover expiry",
			annotations:     map[string]string{disableReconciliationUntilKey: tomorrow.Format(time.RFC3339)},
			existing:        disabled(yesterday, tomorrow),
			wantAnnotations: map[string]string{},
		},
		{
			name:            "explicit false is preserved on cleanup",
			annotations:     map[string]string{disableReconciliationKey: "false", disableReconciliationUntilKey: tomorrow.Format(time.RFC3339)},
			existing:        disabled(yesterday, tomorrow),
			wantAnnotations: map[string]string{disableReconciliationKey: "false"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comp := &apiv1.Composition{}
			comp.Annotations = maps.Clone(tc.annotations)
			comp.Annotations["unrelated"] = "keep"
			comp.Status.DisableReconciliation = tc.existing.DeepCopy()

			status, changed := updateDisableReconciliation(logr.Discard(), comp, now)

			assert.Equal(t, tc.wantStatus, status)
			assert.Equal(t, tc.existing, comp.Status.DisableReconciliation, "the original status must remain available for the status patch")
			assert.Equal(t, tc.wantAnnotations != nil, changed)
			want := tc.wantAnnotations
			if want == nil {
				want = tc.annotations
			}
			want["unrelated"] = "keep"
			require.Equal(t, want, comp.Annotations)
		})
	}
}
