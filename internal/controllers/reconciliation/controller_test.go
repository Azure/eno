package reconciliation

import (
	"context"
	"fmt"
	"testing"
	"time"

	apiv1 "github.com/Azure/eno/api/v1"
	"github.com/Azure/eno/internal/resource"
	"github.com/Azure/eno/internal/testutil"
	"github.com/Azure/eno/internal/testutil/statespace"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestRequeue(t *testing.T) {
	tombstone := newTombstoneSnapshot(t, false)
	foregroundTombstone := newTombstoneSnapshot(t, true)
	now := metav1.Now()

	tests := []struct {
		name             string
		resource         *resource.Snapshot
		ready            *metav1.Time
		minReconcile     time.Duration
		defaultReconcile time.Duration
		expectedResult   time.Duration
	}{
		{
			name: "resource is not ready, requeue after readiness poll interval",
			resource: &resource.Snapshot{
				ReconcileInterval: nil,
			},
			ready:          nil,
			minReconcile:   10 * time.Second,
			expectedResult: 10 * time.Second,
		},
		{
			name:           "completed tombstone does not requeue",
			resource:       tombstone,
			ready:          &now,
			minReconcile:   10 * time.Second,
			expectedResult: 0,
		},
		{
			name:           "incomplete tombstone requeues",
			resource:       tombstone,
			ready:          nil,
			minReconcile:   10 * time.Second,
			expectedResult: 10 * time.Second,
		},
		{
			name:           "foreground tombstone requeues while deletion is pending",
			resource:       foregroundTombstone,
			ready:          &now,
			minReconcile:   10 * time.Second,
			expectedResult: 10 * time.Second,
		},
		{
			name: "resource has reconcile interval less than minReconcileInterval",
			resource: &resource.Snapshot{
				ReconcileInterval: &metav1.Duration{Duration: 5 * time.Second},
			},
			ready:          &metav1.Time{},
			minReconcile:   10 * time.Second,
			expectedResult: 10 * time.Second,
		},
		{
			name: "resource has valid reconcile interval",
			resource: &resource.Snapshot{
				ReconcileInterval: &metav1.Duration{Duration: 15 * time.Second},
			},
			ready:          &metav1.Time{},
			minReconcile:   10 * time.Second,
			expectedResult: 15 * time.Second,
		},
		{
			name: "opts into default reconcile interval without an explicit interval",
			resource: &resource.Snapshot{
				ReconcileInterval:           nil,
				UseDefaultReconcileInterval: true,
			},
			ready:            &metav1.Time{},
			minReconcile:     1 * time.Second,
			defaultReconcile: 15 * time.Second,
			expectedResult:   15 * time.Second,
		},
		{
			name: "explicit reconcile interval wins over the default opt-in",
			resource: &resource.Snapshot{
				ReconcileInterval:           &metav1.Duration{Duration: 15 * time.Second},
				UseDefaultReconcileInterval: true,
			},
			ready:            &metav1.Time{},
			minReconcile:     1 * time.Second,
			defaultReconcile: 5 * time.Second,
			expectedResult:   15 * time.Second,
		},
		{
			name: "default reconcile interval below minReconcileInterval is floored",
			resource: &resource.Snapshot{
				ReconcileInterval:           nil,
				UseDefaultReconcileInterval: true,
			},
			ready:            &metav1.Time{},
			minReconcile:     10 * time.Second,
			defaultReconcile: 5 * time.Second,
			expectedResult:   10 * time.Second,
		},
		{
			name: "no opt-in and no explicit interval does not requeue",
			resource: &resource.Snapshot{
				ReconcileInterval:           nil,
				UseDefaultReconcileInterval: false,
			},
			ready:            &metav1.Time{},
			minReconcile:     10 * time.Second,
			defaultReconcile: 15 * time.Second,
			expectedResult:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := logr.Discard()
			c := &Controller{
				readinessPollInterval:    10 * time.Second,
				minReconcileInterval:     tt.minReconcile,
				defaultReconcileInterval: tt.defaultReconcile,
			}
			if tt.resource.Resource == nil {
				tt.resource.Resource = &resource.Resource{}
			}

			result, err := c.requeue(logger, tt.resource, tt.ready)
			assert.NoError(t, err)
			assert.InDelta(t, tt.expectedResult, result.RequeueAfter, float64(2*time.Second))
		})
	}
}

func newTombstoneSnapshot(t *testing.T, foreground bool) *resource.Snapshot {
	t.Helper()

	deletionStrategy := ""
	if foreground {
		deletionStrategy = `"annotations":{"eno.azure.io/deletion-strategy":"foreground"},`
	}
	slice := &apiv1.ResourceSlice{
		Spec: apiv1.ResourceSliceSpec{
			Resources: []apiv1.Manifest{{
				Deleted: true,
				Manifest: fmt.Sprintf(
					`{"apiVersion":"v1","kind":"ConfigMap","metadata":{%s"name":"test","namespace":"default"}}`,
					deletionStrategy,
				),
			}},
		},
	}
	res, err := resource.FromSlice(context.Background(), &apiv1.Composition{}, slice, 0)
	require.NoError(t, err)
	snapshot, err := res.Snapshot(context.Background(), &apiv1.Composition{}, nil)
	require.NoError(t, err)
	return snapshot
}

func TestBuildNonStrategicPatch_NilPrevious(t *testing.T) {
	ctx := testutil.NewContext(t)
	cli := testutil.NewClient(t)

	// Create
	actual := &corev1.ConfigMap{}
	actual.Name = "test-configmap"
	actual.Namespace = "default"
	actual.Data = map[string]string{"original": "value"}
	require.NoError(t, cli.Create(ctx, actual))

	// Patch
	expected := actual.DeepCopy()
	expected.Data = map[string]string{"added": "value"}
	patch, err := buildNonStrategicPatch(ctx, &apiv1.Composition{}, nil, nil)
	require.NoError(t, err)
	require.NoError(t, cli.Patch(ctx, expected, patch))

	// Verify
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(actual), actual))
	assert.Equal(t, map[string]string{
		"added":    "value",
		"original": "value",
	}, actual.Data)
}

func TestShouldFailOpen(t *testing.T) {
	c := &Controller{failOpen: true}
	assert.True(t, c.shouldFailOpen(nil, &resource.Resource{FailOpen: nil}))
	assert.False(t, c.shouldFailOpen(nil, &resource.Resource{FailOpen: ptr.To(false)}))
	assert.True(t, c.shouldFailOpen(nil, &resource.Resource{FailOpen: ptr.To(true)}))

	c.failOpen = false
	assert.False(t, c.shouldFailOpen(nil, &resource.Resource{FailOpen: nil}))
	assert.False(t, c.shouldFailOpen(nil, &resource.Resource{FailOpen: ptr.To(false)}))
	assert.True(t, c.shouldFailOpen(nil, &resource.Resource{FailOpen: ptr.To(true)}))

	// Foreground deletion: snap.Deleted() && snap.ForegroundDeletion always returns false
	deletedForeground := &resource.Snapshot{
		Resource:           &resource.Resource{},
		Disable:            true, // makes Deleted() return true
		ForegroundDeletion: true,
	}
	c.failOpen = true
	assert.False(t, c.shouldFailOpen(deletedForeground, &resource.Resource{FailOpen: nil}))
	assert.False(t, c.shouldFailOpen(deletedForeground, &resource.Resource{FailOpen: ptr.To(true)}))
	assert.False(t, c.shouldFailOpen(deletedForeground, &resource.Resource{FailOpen: ptr.To(false)}))

	c.failOpen = false
	assert.False(t, c.shouldFailOpen(deletedForeground, &resource.Resource{FailOpen: nil}))
	assert.False(t, c.shouldFailOpen(deletedForeground, &resource.Resource{FailOpen: ptr.To(true)}))
	assert.False(t, c.shouldFailOpen(deletedForeground, &resource.Resource{FailOpen: ptr.To(false)}))

	// Deleted but NOT foreground deletion: normal fail-open logic applies
	deletedBackground := &resource.Snapshot{
		Resource:           &resource.Resource{},
		Disable:            true, // makes Deleted() return true
		ForegroundDeletion: false,
	}
	c.failOpen = true
	assert.True(t, c.shouldFailOpen(deletedBackground, &resource.Resource{FailOpen: nil}))
	assert.True(t, c.shouldFailOpen(deletedBackground, &resource.Resource{FailOpen: ptr.To(true)}))
	assert.False(t, c.shouldFailOpen(deletedBackground, &resource.Resource{FailOpen: ptr.To(false)}))

	c.failOpen = false
	assert.False(t, c.shouldFailOpen(deletedBackground, &resource.Resource{FailOpen: nil}))
	assert.True(t, c.shouldFailOpen(deletedBackground, &resource.Resource{FailOpen: ptr.To(true)}))
	assert.False(t, c.shouldFailOpen(deletedBackground, &resource.Resource{FailOpen: ptr.To(false)}))

	// Not deleted with foreground deletion set: normal fail-open logic applies
	notDeletedForeground := &resource.Snapshot{
		Resource:           &resource.Resource{},
		ForegroundDeletion: true,
	}
	c.failOpen = true
	assert.True(t, c.shouldFailOpen(notDeletedForeground, &resource.Resource{FailOpen: nil}))
	assert.True(t, c.shouldFailOpen(notDeletedForeground, &resource.Resource{FailOpen: ptr.To(true)}))
	assert.False(t, c.shouldFailOpen(notDeletedForeground, &resource.Resource{FailOpen: ptr.To(false)}))
}

func TestSummarizeError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected string
	}{
		{
			name:     "nil error returns empty string",
			err:      nil,
			expected: "",
		},
		{
			name:     "non-status error returns empty string",
			err:      fmt.Errorf("some random error"),
			expected: "",
		},
		{
			name:     "StatusReasonInvalid is captured",
			err:      errors.NewInvalid(schema.GroupKind{Group: "apps", Kind: "Deployment"}, "kube-apiserver", nil),
			expected: "Deployment.apps \"kube-apiserver\" is invalid",
		},
		{
			name:     "StatusReasonInternalError is captured",
			err:      errors.NewInternalError(fmt.Errorf("failed calling webhook")),
			expected: "Internal error occurred: failed calling webhook",
		},
		{
			name:     "StatusReasonBadRequest is captured",
			err:      errors.NewBadRequest("bad request"),
			expected: "bad request",
		},
		{
			name:     "StatusReasonForbidden is captured",
			err:      errors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "test", fmt.Errorf("not allowed")),
			expected: "deployments.apps \"test\" is forbidden: not allowed",
		},
		{
			name:     "StatusReasonNotFound is not captured",
			err:      errors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "deployments"}, "test"),
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := summarizeError(tt.err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestRequeueDoesNotPanic(t *testing.T) {
	type testState struct {
		snapshot *resource.Snapshot
		ready    *metav1.Time
	}

	statespace.Test(func(state *testState) bool {
		c := &Controller{}
		_, err := c.requeue(logr.Discard(), state.snapshot, state.ready)
		require.NoError(t, err)
		return true
	}).
		WithInitialState(func() *testState {
			return &testState{
				snapshot: &resource.Snapshot{
					Resource:          &resource.Resource{},
					ReconcileInterval: &metav1.Duration{Duration: 15 * time.Second},
				},
				ready: &metav1.Time{Time: time.Now()},
			}
		}).
		WithMutation("nil snapshot", func(state *testState) *testState {
			state.snapshot = nil
			return state
		}).
		WithMutation("nil ready", func(state *testState) *testState {
			state.ready = nil
			return state
		}).
		WithMutation("nil reconcile interval", func(state *testState) *testState {
			if state.snapshot != nil {
				state.snapshot.ReconcileInterval = nil
			}
			return state
		}).
		WithMutation("short reconcile interval", func(state *testState) *testState {
			if state.snapshot != nil {
				state.snapshot.ReconcileInterval = &metav1.Duration{Duration: 1 * time.Second}
			}
			return state
		}).
		WithMutation("disable", func(state *testState) *testState {
			if state.snapshot != nil {
				state.snapshot.Disable = true
			}
			return state
		}).
		WithMutation("foreground deletion", func(state *testState) *testState {
			if state.snapshot != nil {
				state.snapshot.ForegroundDeletion = true
			}
			return state
		}).
		WithMutation("orphan", func(state *testState) *testState {
			if state.snapshot != nil {
				state.snapshot.Orphan = true
			}
			return state
		}).
		WithMutation("disable updates", func(state *testState) *testState {
			if state.snapshot != nil {
				state.snapshot.DisableUpdates = true
			}
			return state
		}).
		WithMutation("replace", func(state *testState) *testState {
			if state.snapshot != nil {
				state.snapshot.Replace = true
			}
			return state
		}).
		WithInvariant("doesn't panic", func(state *testState, res bool) bool {
			return res
		}).
		Evaluate(t)
}

func TestMarkResourceAsDeleted(t *testing.T) {
	now := metav1.Now()

	newCurrentWithDeletionTimestamp := func() *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		u.SetDeletionTimestamp(&now)
		return u
	}

	tests := []struct {
		name        string
		current     *unstructured.Unstructured
		snap        *resource.Snapshot
		failingOpen bool
		expected    bool
	}{
		{
			name:     "current is nil - resource does not exist",
			current:  nil,
			snap:     &resource.Snapshot{Resource: &resource.Resource{}},
			expected: true,
		},
		{
			name:     "current has deletion timestamp with background deletion",
			current:  newCurrentWithDeletionTimestamp(),
			snap:     &resource.Snapshot{Resource: &resource.Resource{}, ForegroundDeletion: false},
			expected: true,
		},
		{
			name:     "current has deletion timestamp with foreground deletion",
			current:  newCurrentWithDeletionTimestamp(),
			snap:     &resource.Snapshot{Resource: &resource.Resource{}, ForegroundDeletion: true},
			expected: false,
		},
		{
			name:     "resource is disabled - treated as deleted",
			current:  &unstructured.Unstructured{Object: map[string]any{}},
			snap:     &resource.Snapshot{Resource: &resource.Resource{}, Disable: true},
			expected: true,
		},
		{
			name:     "resource is disabled and orphaned - treated as deleted",
			current:  &unstructured.Unstructured{Object: map[string]any{}},
			snap:     &resource.Snapshot{Resource: &resource.Resource{}, Disable: true, Orphan: true},
			expected: true,
		},
		{
			name:     "resource exists and is not deleting",
			current:  &unstructured.Unstructured{Object: map[string]any{}},
			snap:     &resource.Snapshot{Resource: &resource.Resource{}},
			expected: false,
		},
		{
			name:        "failingOpen but resource not deleted",
			current:     &unstructured.Unstructured{Object: map[string]any{}},
			snap:        &resource.Snapshot{Resource: &resource.Resource{}},
			failingOpen: true,
			expected:    false,
		},
		{
			name:        "disabled resource with failingOpen and no foreground deletion",
			current:     &unstructured.Unstructured{Object: map[string]any{}},
			snap:        &resource.Snapshot{Resource: &resource.Resource{}, Disable: true},
			failingOpen: true,
			expected:    true,
		},
		{
			name:        "disabled resource with failingOpen and foreground deletion - disable takes precedence",
			current:     &unstructured.Unstructured{Object: map[string]any{}},
			snap:        &resource.Snapshot{Resource: &resource.Resource{}, Disable: true, ForegroundDeletion: true},
			failingOpen: true,
			expected:    true,
		},
		{
			name:        "failingOpen with foreground deletion - should not mark as deleted",
			current:     newCurrentWithDeletionTimestamp(),
			snap:        &resource.Snapshot{Resource: &resource.Resource{}, ForegroundDeletion: true},
			failingOpen: true,
			expected:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := markResourceAsDeleted(tt.current, tt.snap, tt.failingOpen)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestShouldDeferDeletion(t *testing.T) {
	existing := &unstructured.Unstructured{Object: map[string]any{}}
	pausedTombstone := func() *resource.Snapshot {
		snap := newTombstoneSnapshot(t, false)
		snap.Paused = true
		return snap
	}

	tests := []struct {
		name     string
		snap     *resource.Snapshot
		current  *unstructured.Unstructured
		expected bool
	}{
		{
			name:    "no snapshot",
			current: existing,
		},
		{
			name:     "paused deletion of an existing object is deferred",
			snap:     pausedTombstone(),
			current:  existing,
			expected: true,
		},
		{
			name: "paused deletion of an object that is already gone is not deferred",
			snap: pausedTombstone(),
		},
		{
			name:    "deletion without a pause is not deferred",
			snap:    newTombstoneSnapshot(t, false),
			current: existing,
		},
		{
			name:    "paused resource that isn't being deleted is not deferred",
			snap:    &resource.Snapshot{Resource: &resource.Resource{}, Paused: true},
			current: existing,
		},
		{
			name:    "paused and permanently disabled resource keeps disable-reconciliation behavior",
			snap:    &resource.Snapshot{Resource: &resource.Resource{}, Paused: true, Disable: true},
			current: existing,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, shouldDeferDeletion(tt.snap, tt.current))
		})
	}
}
