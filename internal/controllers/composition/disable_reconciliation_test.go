package composition

import (
	"testing"
	"time"

	apiv1 "github.com/Azure/eno/api/v1"
	"github.com/Azure/eno/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func newPausedComposition(until string) *apiv1.Composition {
	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Finalizers = []string{EnoCleanupFinalizer}
	comp.Spec.Synthesizer.Name = "test-synth"
	comp.Annotations = map[string]string{apiv1.DisableReconciliationUntilAnnotation: until, "unrelated": "keep"}
	return comp
}

func TestDisableReconciliationUntil(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	t.Run("pending pause is left in place", func(t *testing.T) {
		ctx := testutil.NewContext(t)
		comp := newPausedComposition("2026-12-17")
		cli := testutil.NewClient(t, comp)
		c := &compositionController{client: cli}

		removed, err := c.removeExpiredDisableReconciliation(ctx, comp, now)
		require.NoError(t, err)
		assert.False(t, removed)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(comp), comp))
		assert.Equal(t, "2026-12-17", comp.Annotations[apiv1.DisableReconciliationUntilAnnotation])
	})

	t.Run("invalid value is left in place", func(t *testing.T) {
		ctx := testutil.NewContext(t)
		comp := newPausedComposition("next tuesday")
		cli := testutil.NewClient(t, comp)
		c := &compositionController{client: cli}

		removed, err := c.removeExpiredDisableReconciliation(ctx, comp, now)
		require.NoError(t, err)
		assert.False(t, removed)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(comp), comp))
		assert.Equal(t, "next tuesday", comp.Annotations[apiv1.DisableReconciliationUntilAnnotation])
	})

	t.Run("expired pause is removed", func(t *testing.T) {
		ctx := testutil.NewContext(t)
		comp := newPausedComposition("2026-12-16 12:00")
		comp.Annotations["eno.azure.io/disable-reconciliation"] = "true"
		cli := testutil.NewClient(t, comp)
		c := &compositionController{client: cli}

		removed, err := c.removeExpiredDisableReconciliation(ctx, comp, now)
		require.NoError(t, err)
		assert.True(t, removed)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(comp), comp))
		assert.Equal(t, map[string]string{"eno.azure.io/disable-reconciliation": "true", "unrelated": "keep"}, comp.Annotations, "only the expired annotation is removed")
	})

	t.Run("expired pause set by the symphony variation is left in place", func(t *testing.T) {
		ctx := testutil.NewContext(t)
		until := now.Add(-time.Hour).Format(time.RFC3339)
		sym := &apiv1.Symphony{}
		sym.Name = "test-sym"
		sym.Namespace = "default"
		sym.UID = "test-uid"
		sym.Spec.Variations = []apiv1.Variation{{
			Synthesizer: apiv1.SynthesizerRef{Name: "test-synth"},
			Annotations: map[string]string{apiv1.DisableReconciliationUntilAnnotation: until},
		}}
		comp := newPausedComposition(until)
		comp.OwnerReferences = []metav1.OwnerReference{{APIVersion: "eno.azure.io/v1", Kind: "Symphony", Name: sym.Name, UID: sym.UID, Controller: ptr.To(true)}}
		cli := testutil.NewClient(t, comp, sym)
		c := &compositionController{client: cli}

		removed, err := c.removeExpiredDisableReconciliation(ctx, comp, now)
		require.NoError(t, err)
		assert.False(t, removed)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(comp), comp))
		assert.Equal(t, until, comp.Annotations[apiv1.DisableReconciliationUntilAnnotation])
	})

	t.Run("reconcile removes an expired pause", func(t *testing.T) {
		ctx := testutil.NewContext(t)
		comp := newPausedComposition(time.Now().Add(-time.Minute).UTC().Format(time.RFC3339))
		cli := testutil.NewClient(t, comp)
		c := &compositionController{client: cli}

		_, err := c.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(comp)})
		require.NoError(t, err)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(comp), comp))
		assert.NotContains(t, comp.Annotations, apiv1.DisableReconciliationUntilAnnotation)
	})
}
