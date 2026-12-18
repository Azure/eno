package symphony

import (
	"reflect"
	"testing"
	"time"

	apiv1 "github.com/Azure/eno/api/v1"
	"github.com/Azure/eno/internal/controllers/composition"
	"github.com/Azure/eno/internal/controllers/scheduling"
	"github.com/Azure/eno/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestBasics(t *testing.T) {
	ctx := testutil.NewContext(t)
	mgr := testutil.NewManager(t)
	cli := mgr.GetClient()
	err := NewController(mgr.Manager)
	require.NoError(t, err)
	mgr.Start(t)

	// Create the symphony
	sym := &apiv1.Symphony{}
	sym.Name = "test-symphony"
	sym.Namespace = "default"
	sym.Spec.Bindings = []apiv1.Binding{
		{
			Key:      "foo",
			Resource: apiv1.ResourceBinding{Name: "test-resource-1"},
		},
		{
			Key:      "bar",
			Resource: apiv1.ResourceBinding{Name: "test-resource-2"},
		},
	}
	sym.Spec.Variations = []apiv1.Variation{
		{
			Synthesizer: apiv1.SynthesizerRef{Name: "foosynth"},
			Labels:      map[string]string{"foo": "bar"},
			Annotations: map[string]string{"foo": "bar"},
		},
		{
			Synthesizer: apiv1.SynthesizerRef{Name: "barsynth"},
			Labels:      map[string]string{"foo": "bar"},
			Annotations: map[string]string{"foo": "bar"},
		},
	}
	sym.Spec.SynthesisEnv = []apiv1.EnvVar{
		{
			Name:  "some_env",
			Value: "some-value",
		},
	}
	err = cli.Create(ctx, sym)
	require.NoError(t, err)

	// Exactly one composition should eventually be created for each synth
	testutil.Eventually(t, func() bool {
		comps := &apiv1.CompositionList{}
		err := cli.List(ctx, comps)
		if err != nil && len(comps.Items) < 2 {
			return false
		}
		synthsSeen := map[string]struct{}{}
		for _, comp := range comps.Items {
			comp := comp
			if !reflect.DeepEqual(sym.Spec.Bindings, comp.Spec.Bindings) ||
				!reflect.DeepEqual(comp.Annotations, map[string]string{"foo": "bar"}) ||
				!reflect.DeepEqual(comp.Labels, map[string]string{"foo": "bar"}) ||
				!reflect.DeepEqual(comp.Spec.SynthesisEnv, []apiv1.EnvVar{{Name: "some_env", Value: "some-value"}}) {
				t.Logf("composition %q was not replicated correctly", comp.Name)
				return false
			}
			synthsSeen[comp.Spec.Synthesizer.Name] = struct{}{}
		}
		if len(synthsSeen) > 2 {
			t.Logf("wrong number of synths seen: %d", len(synthsSeen))
			return false
		}
		for _, v := range sym.Spec.Variations {
			if _, ok := synthsSeen[v.Synthesizer.Name]; !ok {
				t.Logf("didn't see composition for synth %q", v.Synthesizer.Name)
				return false
			}
		}
		return true
	})

	// Mark each composition as reconciled
	comps := &apiv1.CompositionList{}
	err = cli.List(ctx, comps)
	require.NoError(t, err)
	for _, comp := range comps.Items {
		comp.Status.CurrentSynthesis = &apiv1.Synthesis{Reconciled: ptr.To(metav1.Now()), ObservedCompositionGeneration: comp.Generation}
		err = cli.Status().Update(ctx, &comp)
		require.NoError(t, err)
	}

	// The symphony should eventually be marked as reconciled
	testutil.Eventually(t, func() bool {
		err := cli.Get(ctx, client.ObjectKeyFromObject(sym), sym)
		return err == nil && sym.Status.Reconciled != nil
	})

	// Update the bindings and prove the new bindings are replicated to the compositions
	err = retry.RetryOnConflict(testutil.Backoff, func() error {
		cli.Get(ctx, client.ObjectKeyFromObject(sym), sym)
		sym.Spec.Bindings = []apiv1.Binding{{Key: "new-binding", Resource: apiv1.ResourceBinding{Name: "foo"}}}
		return cli.Update(ctx, sym)
	})
	require.NoError(t, err)

	testutil.Eventually(t, func() bool {
		comps := &apiv1.CompositionList{}
		err := cli.List(ctx, comps)
		if err != nil && len(comps.Items) < 2 {
			return false
		}
		for _, comp := range comps.Items {
			if !reflect.DeepEqual(sym.Spec.Bindings, comp.Spec.Bindings) {
				t.Logf("composition %q has incorrect bindings", comp.Name)
				return false
			}
		}
		return true
	})

	// Because the compositions have been updated, the symphony should be marked as not reconciled
	testutil.Eventually(t, func() bool {
		err := cli.Get(ctx, client.ObjectKeyFromObject(sym), sym)
		return err == nil && sym.Status.Reconciled == nil
	})

	// Update the labels and annotations and prove they're replicated to the compositions
	err = retry.RetryOnConflict(testutil.Backoff, func() error {
		cli.Get(ctx, client.ObjectKeyFromObject(sym), sym)
		for i := range sym.Spec.Variations {
			sym.Spec.Variations[i].Labels = map[string]string{"foo": "baz"}
			sym.Spec.Variations[i].Annotations = map[string]string{"foo": "baz"}
		}
		return cli.Update(ctx, sym)
	})
	require.NoError(t, err)

	testutil.Eventually(t, func() bool {
		comps := &apiv1.CompositionList{}
		err := cli.List(ctx, comps)
		if err != nil && len(comps.Items) < 2 {
			return false
		}
		for _, comp := range comps.Items {
			if comp.Labels == nil ||
				comp.Labels["foo"] != "baz" ||
				comp.Annotations == nil ||
				comp.Annotations["foo"] != "baz" {
				t.Logf("composition %q doesn't have the expected labels and annotations", comp.Name)
				return false
			}
		}
		return true
	})

	// Test deletion
	require.NoError(t, cli.Delete(ctx, sym))
	testutil.Eventually(t, func() bool {
		return errors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(sym), sym))
	})

	comps = &apiv1.CompositionList{}
	err = cli.List(ctx, comps)
	require.NoError(t, err)
	assert.Len(t, comps.Items, 0)
}

func TestManualDisableReconciliation(t *testing.T) {
	ctx := testutil.NewContext(t)
	mgr := testutil.NewManager(t)
	cli := mgr.GetClient()
	reader := mgr.GetAPIReader()
	require.NoError(t, NewController(mgr.Manager))
	mgr.Start(t)

	sym := &apiv1.Symphony{}
	sym.Name, sym.Namespace = "manual-disable", "default"
	sym.Spec.Variations = []apiv1.Variation{variation("manual")}
	require.NoError(t, cli.Create(ctx, sym))

	comps := &apiv1.CompositionList{}
	testutil.Eventually(t, func() bool {
		return reader.List(ctx, comps) == nil && len(comps.Items) == 1
	})
	comp := &comps.Items[0]
	comp.Status.Simplified = &apiv1.SimplifiedStatus{Status: "Ready"}
	require.NoError(t, cli.Status().Update(ctx, comp))
	original := comp.DeepCopy()
	key := client.ObjectKeyFromObject(comp)

	waitFor := func(condition func(*apiv1.DisableReconciliationStatus) bool) {
		t.Helper()
		testutil.Eventually(t, func() bool {
			comp = &apiv1.Composition{}
			require.NoError(t, reader.Get(ctx, key, comp))
			return condition(comp.Status.DisableReconciliation)
		})
		assert.Equal(t, original.Spec, comp.Spec)
		assert.Equal(t, original.Generation, comp.Generation)
		assert.Equal(t, original.Status.Simplified, comp.Status.Simplified)
		assert.Equal(t, "keep", comp.Annotations["unrelated"])
	}

	// Only the Composition changes; its owner must observe the annotation update.
	comp.Annotations = map[string]string{disableReconciliationKey: "true", "unrelated": "keep"}
	earliest := time.Now().Truncate(time.Second)
	require.NoError(t, cli.Update(ctx, comp))
	waitFor(func(s *apiv1.DisableReconciliationStatus) bool {
		return s != nil && s.Disabled && s.DisableUntil != nil
	})
	status := comp.Status.DisableReconciliation
	first := status.DisableReconciliationFirstObservedTime
	require.False(t, first.Time.Before(earliest))
	require.False(t, first.Time.After(time.Now()))
	assert.Equal(t, 7*24*time.Hour, status.DisableUntil.Sub(first.Time))
	assert.Equal(t, status.DisableUntil.UTC().Format(time.RFC3339), comp.Annotations[disableReconciliationUntilKey])
	assert.Equal(t, "true", comp.Annotations[disableReconciliationKey])

	// An invalid extension must not remove the disable or retain the old deadline in status.
	comp.Annotations[disableReconciliationUntilKey] = "invalid"
	require.NoError(t, cli.Update(ctx, comp))
	waitFor(func(s *apiv1.DisableReconciliationStatus) bool {
		return s != nil && s.Disabled && s.DisableUntil == nil
	})
	assert.Equal(t, "true", comp.Annotations[disableReconciliationKey])
	assert.Equal(t, "invalid", comp.Annotations[disableReconciliationUntilKey])

	extended := first.Add(14 * 24 * time.Hour)
	comp.Annotations[disableReconciliationUntilKey] = extended.UTC().Format(time.RFC3339)
	require.NoError(t, cli.Update(ctx, comp))
	waitFor(func(s *apiv1.DisableReconciliationStatus) bool {
		return s != nil && s.Disabled && s.DisableUntil != nil && s.DisableUntil.Time.Equal(extended)
	})
	assert.Equal(t, first, comp.Status.DisableReconciliation.DisableReconciliationFirstObservedTime)
	assert.Equal(t, extended.UTC().Format(time.RFC3339), comp.Annotations[disableReconciliationUntilKey])

	delete(comp.Annotations, disableReconciliationKey)
	require.NoError(t, cli.Update(ctx, comp))
	waitFor(func(s *apiv1.DisableReconciliationStatus) bool {
		return s == nil
	})
	assert.NotContains(t, comp.Annotations, disableReconciliationUntilKey)

	// Expire a second disable through the API rather than waiting for a timer.
	comp.Annotations[disableReconciliationKey] = "true"
	comp.Annotations[disableReconciliationUntilKey] = extended.UTC().Format(time.RFC3339)
	require.NoError(t, cli.Update(ctx, comp))
	waitFor(func(s *apiv1.DisableReconciliationStatus) bool {
		return s != nil && s.Disabled && s.DisableUntil != nil
	})
	comp.Annotations[disableReconciliationUntilKey] = first.Add(-time.Hour).UTC().Format(time.RFC3339)
	require.NoError(t, cli.Update(ctx, comp))
	waitFor(func(s *apiv1.DisableReconciliationStatus) bool {
		return s == nil
	})
	assert.NotContains(t, comp.Annotations, disableReconciliationKey)
	assert.NotContains(t, comp.Annotations, disableReconciliationUntilKey)
}

func TestDisableReconciliationExistingComposition(t *testing.T) {
	ctx := testutil.NewContext(t)
	mgr := testutil.NewManager(t)
	cli := mgr.GetClient()
	reader := mgr.GetAPIReader()
	require.NoError(t, NewController(mgr.Manager))

	sym := &apiv1.Symphony{}
	sym.Name, sym.Namespace = "existing-disable", "default"
	sym.Spec.Variations = []apiv1.Variation{variation("manual"), variation("permanent")}
	sym.Spec.Variations[1].Annotations = map[string]string{disableReconciliationKey: "true"}
	require.NoError(t, cli.Create(ctx, sym))

	// Both Compositions are already disabled when the controller starts.
	for _, v := range sym.Spec.Variations {
		comp := &apiv1.Composition{}
		comp.Name, comp.Namespace = v.Synthesizer.Name, sym.Namespace
		comp.Spec.Synthesizer = v.Synthesizer
		comp.Annotations = map[string]string{disableReconciliationKey: "true"}
		require.NoError(t, controllerutil.SetControllerReference(sym, comp, mgr.GetScheme()))
		require.NoError(t, cli.Create(ctx, comp))
	}
	mgr.Start(t)

	manualKey := client.ObjectKey{Name: "manual", Namespace: sym.Namespace}
	testutil.Eventually(t, func() bool {
		comp := &apiv1.Composition{}
		require.NoError(t, reader.Get(ctx, manualKey, comp))
		return comp.Annotations[disableReconciliationUntilKey] != "" && comp.Status.DisableReconciliation != nil
	})
	permanent := &apiv1.Composition{}
	require.NoError(t, reader.Get(ctx, client.ObjectKey{Name: "permanent", Namespace: sym.Namespace}, permanent))
	assert.Equal(t, "true", permanent.Annotations[disableReconciliationKey])
	assert.NotContains(t, permanent.Annotations, disableReconciliationUntilKey)
	assert.Nil(t, permanent.Status.DisableReconciliation)

	// Transfer ownership and explicitly prune the old expiry.
	require.NoError(t, reader.Get(ctx, client.ObjectKeyFromObject(sym), sym))
	before := sym.DeepCopy()
	sym.Spec.Variations[0].Annotations = map[string]string{disableReconciliationKey: "true", disableReconciliationUntilKey: ""}
	require.NoError(t, cli.Patch(ctx, sym, client.MergeFrom(before)))
	testutil.Eventually(t, func() bool {
		current := &apiv1.Symphony{}
		require.NoError(t, reader.Get(ctx, client.ObjectKeyFromObject(sym), current))
		return current.Status.ObservedGeneration == sym.Generation
	})
	for _, name := range []string{"manual", "permanent"} {
		comp := &apiv1.Composition{}
		require.NoError(t, reader.Get(ctx, client.ObjectKey{Name: name, Namespace: sym.Namespace}, comp))
		assert.Equal(t, "true", comp.Annotations[disableReconciliationKey], name)
		assert.NotContains(t, comp.Annotations, disableReconciliationUntilKey, name)
		assert.Nil(t, comp.Status.DisableReconciliation, name)
	}
}

func TestDisableReconciliationConflict(t *testing.T) {
	ctx := testutil.NewContext(t)
	mgr := testutil.NewManager(t)
	cli := mgr.GetClient()
	c := &symphonyController{client: cli}
	v := variation("manual")
	comp := &apiv1.Composition{}
	comp.Name, comp.Namespace = "extended-disable", "default"
	comp.Spec.Synthesizer = v.Synthesizer
	comp.Annotations = map[string]string{
		disableReconciliationKey:      "true",
		disableReconciliationUntilKey: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	}
	require.NoError(t, cli.Create(ctx, comp))

	// Reconcile the stale object deterministically after an operator extends the deadline.
	stale := comp.DeepCopy()
	extended := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	comp.Annotations[disableReconciliationUntilKey] = extended
	require.NoError(t, cli.Update(ctx, comp))
	_, err := c.syncDisableReconciliation(ctx, &v, stale)
	require.True(t, errors.IsConflict(err), "expected a conflict, got %v", err)

	key := client.ObjectKeyFromObject(comp)
	fresh := &apiv1.Composition{}
	require.NoError(t, mgr.GetAPIReader().Get(ctx, key, fresh))
	require.Equal(t, comp.Annotations, fresh.Annotations)
	require.Nil(t, fresh.Status.DisableReconciliation)

	changed, err := c.syncDisableReconciliation(ctx, &v, fresh)
	require.NoError(t, err)
	require.True(t, changed)
	stored := &apiv1.Composition{}
	require.NoError(t, mgr.GetAPIReader().Get(ctx, key, stored))
	require.NotNil(t, stored.Status.DisableReconciliation)
	require.NotNil(t, stored.Status.DisableReconciliation.DisableUntil)
	assert.Equal(t, extended, stored.Status.DisableReconciliation.DisableUntil.UTC().Format(time.RFC3339))

	version := stored.ResourceVersion
	changed, err = c.syncDisableReconciliation(ctx, &v, stored)
	require.NoError(t, err)
	assert.False(t, changed)
	require.NoError(t, mgr.GetAPIReader().Get(ctx, key, fresh))
	assert.Equal(t, version, fresh.ResourceVersion)
}

// TestSymphonyDuplicateCleanup proves that the newest compositions are deleted if multiple exist for a given synthesizer.
func TestSymphonyDuplicateCleanup(t *testing.T) {
	ctx := testutil.NewContext(t)
	cli := testutil.NewClient(t)
	s := &symphonyController{client: cli}

	sym := &apiv1.Symphony{}
	sym.Name = "test"
	sym.Namespace = "default"
	sym.Spec.Variations = []apiv1.Variation{{Synthesizer: apiv1.SynthesizerRef{Name: "foo"}}}
	require.NoError(t, cli.Create(ctx, sym))

	comp := apiv1.Composition{}
	now := metav1.Now()
	comp.CreationTimestamp = metav1.NewTime(now.Add(time.Second))
	comp.Name = "foo"
	comp.Spec.Synthesizer.Name = "foo"

	comp2 := apiv1.Composition{}
	comp2.CreationTimestamp = now
	comp2.Name = "bar"
	comp2.Spec.Synthesizer.Name = "foo"

	comps := &apiv1.CompositionList{Items: []apiv1.Composition{comp, comp2}}
	_, err := s.reconcileReverse(ctx, sym, comps)
	require.EqualError(t, err, `deleting duplicate composition: compositions.eno.azure.io "bar" not found`)
}

func TestBuildStatus(t *testing.T) {
	c := &symphonyController{}

	t.Run("empty", func(t *testing.T) {
		symph := &apiv1.Symphony{}
		symph.Generation = 123

		comps := &apiv1.CompositionList{}

		status := c.buildStatus(symph, comps)
		assert.Equal(t, apiv1.SymphonyStatus{
			ObservedGeneration: symph.Generation,
		}, status)
	})

	t.Run("one ready", func(t *testing.T) {
		readyTime := ptr.To(metav1.NewTime(time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)))

		symph := &apiv1.Symphony{
			Spec: apiv1.SymphonySpec{
				Variations: []apiv1.Variation{
					{Synthesizer: apiv1.SynthesizerRef{Name: "foo"}},
				},
			},
		}
		comps := &apiv1.CompositionList{}
		comps.Items = []apiv1.Composition{{
			Spec: apiv1.CompositionSpec{
				Synthesizer: apiv1.SynthesizerRef{Name: "foo"},
			},
			Status: apiv1.CompositionStatus{
				CurrentSynthesis: &apiv1.Synthesis{
					Ready: readyTime,
				},
			},
		}}

		status := c.buildStatus(symph, comps)
		assert.Equal(t, apiv1.SymphonyStatus{
			Ready: readyTime,
		}, status)
	})

	t.Run("one ready, one not ready", func(t *testing.T) {
		readyTime := ptr.To(metav1.NewTime(time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)))

		symph := &apiv1.Symphony{
			Spec: apiv1.SymphonySpec{
				Variations: []apiv1.Variation{
					{Synthesizer: apiv1.SynthesizerRef{Name: "foo"}},
					{Synthesizer: apiv1.SynthesizerRef{Name: "bar"}},
				},
			},
		}
		comps := &apiv1.CompositionList{}
		comps.Items = []apiv1.Composition{
			{
				Spec: apiv1.CompositionSpec{
					Synthesizer: apiv1.SynthesizerRef{Name: "foo"},
				},
				Status: apiv1.CompositionStatus{
					CurrentSynthesis: &apiv1.Synthesis{
						Ready: readyTime,
					},
				},
			},
			{
				Spec: apiv1.CompositionSpec{
					Synthesizer: apiv1.SynthesizerRef{Name: "bar"},
				},
				Status: apiv1.CompositionStatus{
					CurrentSynthesis: &apiv1.Synthesis{
						Ready: nil,
					},
				},
			},
		}

		status := c.buildStatus(symph, comps)
		assert.Equal(t, apiv1.SymphonyStatus{}, status)
	})

	t.Run("one ready, one not ready but optional", func(t *testing.T) {
		readyTime := ptr.To(metav1.NewTime(time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)))

		symph := &apiv1.Symphony{
			Spec: apiv1.SymphonySpec{
				Variations: []apiv1.Variation{
					{Synthesizer: apiv1.SynthesizerRef{Name: "foo"}},
					{Synthesizer: apiv1.SynthesizerRef{Name: "bar"}, Optional: true},
				},
			},
		}
		comps := &apiv1.CompositionList{}
		comps.Items = []apiv1.Composition{
			{
				Spec: apiv1.CompositionSpec{
					Synthesizer: apiv1.SynthesizerRef{Name: "foo"},
				},
				Status: apiv1.CompositionStatus{
					CurrentSynthesis: &apiv1.Synthesis{
						Ready: readyTime,
					},
				},
			},
			{
				Spec: apiv1.CompositionSpec{
					Synthesizer: apiv1.SynthesizerRef{Name: "bar"},
				},
				Status: apiv1.CompositionStatus{
					CurrentSynthesis: &apiv1.Synthesis{
						Ready: nil,
					},
				},
			},
		}

		status := c.buildStatus(symph, comps)
		assert.Equal(t, apiv1.SymphonyStatus{
			Ready: readyTime,
		}, status)
	})

	t.Run("two ready", func(t *testing.T) {
		readyTime := ptr.To(metav1.NewTime(time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)))

		symph := &apiv1.Symphony{
			Spec: apiv1.SymphonySpec{
				Variations: []apiv1.Variation{
					{Synthesizer: apiv1.SynthesizerRef{Name: "foo"}},
					{Synthesizer: apiv1.SynthesizerRef{Name: "bar"}},
				},
			},
		}
		comps := &apiv1.CompositionList{}
		comps.Items = []apiv1.Composition{
			{
				Spec: apiv1.CompositionSpec{
					Synthesizer: apiv1.SynthesizerRef{Name: "foo"},
				},
				Status: apiv1.CompositionStatus{
					CurrentSynthesis: &apiv1.Synthesis{
						Ready: readyTime,
					},
				},
			},
			{
				Spec: apiv1.CompositionSpec{
					Synthesizer: apiv1.SynthesizerRef{Name: "bar"},
				},
				Status: apiv1.CompositionStatus{
					CurrentSynthesis: &apiv1.Synthesis{
						Ready: ptr.To(metav1.NewTime(readyTime.Add(-time.Second))),
					},
				},
			},
		}

		status := c.buildStatus(symph, comps)
		assert.Equal(t, apiv1.SymphonyStatus{
			Ready: readyTime,
		}, status)
	})
}

func TestGetBindings(t *testing.T) {
	tcs := []struct {
		name             string
		symph            apiv1.Symphony
		variation        apiv1.Variation
		expectedBindings []apiv1.Binding
	}{
		{
			name: "just symphony bindings",
			symph: apiv1.Symphony{
				Spec: apiv1.SymphonySpec{
					Bindings: []apiv1.Binding{
						{Key: "bnd-1"},
					},
				},
			},
			expectedBindings: []apiv1.Binding{
				{Key: "bnd-1"},
			},
		},
		{
			name: "just variation bindings",
			variation: apiv1.Variation{
				Bindings: []apiv1.Binding{
					{Key: "bnd-1"},
				},
			},
			expectedBindings: []apiv1.Binding{
				{Key: "bnd-1"},
			},
		},
		{
			name: "symphony and variation bindings",
			variation: apiv1.Variation{
				Bindings: []apiv1.Binding{
					{Key: "bnd-1"},
				},
			},
			symph: apiv1.Symphony{
				Spec: apiv1.SymphonySpec{
					Bindings: []apiv1.Binding{
						{Key: "bnd-2"},
					},
				},
			},
			expectedBindings: []apiv1.Binding{
				{Key: "bnd-1"},
				{Key: "bnd-2"},
			},
		},
		{
			name: "symphony and variation bindings with dups",
			variation: apiv1.Variation{
				Bindings: []apiv1.Binding{
					{Key: "bnd-1"},
					{Key: "bnd-1"},
				},
			},
			symph: apiv1.Symphony{
				Spec: apiv1.SymphonySpec{
					Bindings: []apiv1.Binding{
						{Key: "bnd-2"},
						{Key: "bnd-2"},
					},
				},
			},
			expectedBindings: []apiv1.Binding{
				{Key: "bnd-1"},
				{Key: "bnd-2"},
			},
		},
		{
			name: "variation takes precedence over symphony",
			variation: apiv1.Variation{
				Bindings: []apiv1.Binding{
					{Key: "bnd-1", Resource: apiv1.ResourceBinding{Name: "from-variation"}},
				},
			},
			symph: apiv1.Symphony{
				Spec: apiv1.SymphonySpec{
					Bindings: []apiv1.Binding{
						{Key: "bnd-1", Resource: apiv1.ResourceBinding{Name: "from-symphony"}},
					},
				},
			},
			expectedBindings: []apiv1.Binding{
				{Key: "bnd-1", Resource: apiv1.ResourceBinding{Name: "from-variation"}},
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			actualBindings := getBindings(&tc.symph, &tc.variation)
			require.ElementsMatch(t, tc.expectedBindings, actualBindings)
		})
	}
}

func TestGetSynthesisEnv(t *testing.T) {
	tcs := []struct {
		name        string
		symph       apiv1.Symphony
		variation   apiv1.Variation
		expectedEnv []apiv1.EnvVar
	}{
		{
			name: "just symphony env",
			symph: apiv1.Symphony{
				Spec: apiv1.SymphonySpec{
					SynthesisEnv: []apiv1.EnvVar{{Name: "var1", Value: "val1"}},
				},
			},
			expectedEnv: []apiv1.EnvVar{{Name: "var1", Value: "val1"}},
		},
		{
			name: "just variation env",
			variation: apiv1.Variation{
				SynthesisEnv: []apiv1.EnvVar{{Name: "var1", Value: "val1"}},
			},
			expectedEnv: []apiv1.EnvVar{{Name: "var1", Value: "val1"}},
		},
		{
			name: "symphony and variation env",
			variation: apiv1.Variation{
				SynthesisEnv: []apiv1.EnvVar{{Name: "var1", Value: "val1"}},
			},
			symph: apiv1.Symphony{
				Spec: apiv1.SymphonySpec{
					SynthesisEnv: []apiv1.EnvVar{{Name: "var2", Value: "val2"}},
				},
			},
			expectedEnv: []apiv1.EnvVar{{Name: "var1", Value: "val1"}, {Name: "var2", Value: "val2"}},
		},
		{
			name: "symphony and variation env with dups",
			variation: apiv1.Variation{
				SynthesisEnv: []apiv1.EnvVar{{Name: "var1", Value: "val1"}, {Name: "val2", Value: "var2"}},
			},
			symph: apiv1.Symphony{
				Spec: apiv1.SymphonySpec{
					SynthesisEnv: []apiv1.EnvVar{{Name: "var1", Value: "val1"}, {Name: "val2", Value: "var2"}},
				},
			},
			expectedEnv: []apiv1.EnvVar{{Name: "var1", Value: "val1"}, {Name: "val2", Value: "var2"}},
		},
		{
			name: "variation takes precedence over symphony",
			variation: apiv1.Variation{
				SynthesisEnv: []apiv1.EnvVar{{Name: "var1", Value: "comp-override"}, {Name: "val2", Value: "var2"}},
			},
			symph: apiv1.Symphony{
				Spec: apiv1.SymphonySpec{
					SynthesisEnv: []apiv1.EnvVar{{Name: "var1", Value: "val1"}, {Name: "val2", Value: "var2"}},
				},
			},
			expectedEnv: []apiv1.EnvVar{{Name: "var1", Value: "comp-override"}, {Name: "val2", Value: "var2"}},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			actualEnv := getSynthesisEnv(&tc.symph, &tc.variation)
			require.ElementsMatch(t, tc.expectedEnv, actualEnv)
		})
	}
}

func TestCoalesceMetadata(t *testing.T) {
	tests := []struct {
		name           string
		variation      *apiv1.Variation
		existing       *apiv1.Composition
		expectedLabels map[string]string
		expectedAnnos  map[string]string
		expectedChange bool
	}{
		{
			name: "no labels or annotations - no change",
			variation: &apiv1.Variation{
				Labels:      map[string]string{},
				Annotations: map[string]string{},
			},
			existing: &apiv1.Composition{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      map[string]string{},
					Annotations: map[string]string{},
				},
			},
			expectedLabels: map[string]string{},
			expectedAnnos:  map[string]string{},
			expectedChange: false,
		},
		{
			name: "new label added",
			variation: &apiv1.Variation{
				Labels: map[string]string{
					"label1": "value1",
				},
				Annotations: map[string]string{},
			},
			existing: &apiv1.Composition{
				ObjectMeta: metav1.ObjectMeta{},
			},
			expectedLabels: map[string]string{
				"label1": "value1",
			},
			expectedAnnos:  map[string]string{},
			expectedChange: true,
		},
		{
			name: "existing label modified",
			variation: &apiv1.Variation{
				Labels: map[string]string{
					"label1": "newValue",
				},
				Annotations: map[string]string{},
			},
			existing: &apiv1.Composition{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"label1": "oldValue",
					},
					Annotations: map[string]string{},
				},
			},
			expectedLabels: map[string]string{
				"label1": "newValue",
			},
			expectedAnnos:  map[string]string{},
			expectedChange: true,
		},
		{
			name: "new annotation added",
			variation: &apiv1.Variation{
				Labels: map[string]string{},
				Annotations: map[string]string{
					"anno1": "value1",
				},
			},
			existing: &apiv1.Composition{
				ObjectMeta: metav1.ObjectMeta{},
			},
			expectedLabels: map[string]string{},
			expectedAnnos: map[string]string{
				"anno1": "value1",
			},
			expectedChange: true,
		},
		{
			name: "label and annotation modified",
			variation: &apiv1.Variation{
				Labels: map[string]string{
					"label1": "newValue",
				},
				Annotations: map[string]string{
					"anno1": "newValue",
				},
			},
			existing: &apiv1.Composition{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"label1": "oldValue",
					},
					Annotations: map[string]string{
						"anno1": "oldValue",
					},
				},
			},
			expectedLabels: map[string]string{
				"label1": "newValue",
			},
			expectedAnnos: map[string]string{
				"anno1": "newValue",
			},
			expectedChange: true,
		},
		{
			name: "no change in labels and annotations",
			variation: &apiv1.Variation{
				Labels: map[string]string{
					"label1": "value1",
				},
				Annotations: map[string]string{
					"anno1": "value1",
				},
			},
			existing: &apiv1.Composition{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"label1": "value1",
					},
					Annotations: map[string]string{
						"anno1": "value1",
					},
				},
			},
			expectedLabels: map[string]string{
				"label1": "value1",
			},
			expectedAnnos: map[string]string{
				"anno1": "value1",
			},
			expectedChange: false,
		},
		{
			name: "empty string annotations are skipped",
			variation: &apiv1.Variation{
				Labels: map[string]string{
					"label1": "value1",
				},
				Annotations: map[string]string{
					"anno1": "value1",
					"anno2": "", // Empty string should be skipped
				},
			},
			existing: &apiv1.Composition{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{},
					Annotations: map[string]string{
						"anno2": "existingValue", // Should remain unchanged
					},
				},
			},
			expectedLabels: map[string]string{
				"label1": "value1",
			},
			expectedAnnos: map[string]string{
				"anno1": "value1",
				"anno2": "existingValue", // Should not be overwritten by empty string
			},
			expectedChange: true,
		},
		{
			name: "empty string label does not exist - no change",
			variation: &apiv1.Variation{
				Labels: map[string]string{
					"label1": "",
					"label2": "value2",
				},
				Annotations: map[string]string{},
			},
			existing: &apiv1.Composition{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"label3": "value3",
					},
					Annotations: map[string]string{},
				},
			},
			expectedLabels: map[string]string{
				"label2": "value2",
				"label3": "value3",
			},
			expectedAnnos:  map[string]string{},
			expectedChange: true,
		},
		{
			name: "multiple empty string labels pruned",
			variation: &apiv1.Variation{
				Labels: map[string]string{
					"label1": "",
					"label2": "",
					"label3": "value3",
				},
				Annotations: map[string]string{},
			},
			existing: &apiv1.Composition{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"label1": "value1",
						"label2": "value2",
						"label4": "value4",
					},
					Annotations: map[string]string{},
				},
			},
			expectedLabels: map[string]string{
				"label3": "value3",
				"label4": "value4",
			},
			expectedAnnos:  map[string]string{},
			expectedChange: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed := coalesceMetadata(tt.variation, tt.existing)

			assert.Equal(t, tt.expectedChange, changed)
			assert.Equal(t, tt.expectedLabels, tt.existing.Labels)
			assert.Equal(t, tt.expectedAnnos, tt.existing.Annotations)
		})
	}
}

func TestPruneAnnotationsOrdering(t *testing.T) {
	ctx := testutil.NewContext(t)
	mgr := testutil.NewManager(t)
	cli := mgr.GetClient()
	err := NewController(mgr.Manager)
	require.NoError(t, err)
	mgr.Start(t)

	sym := &apiv1.Symphony{}
	sym.Name = "test-symphony"
	sym.Namespace = "default"
	sym.Spec.Variations = []apiv1.Variation{
		{
			Synthesizer: apiv1.SynthesizerRef{Name: "synth1"},
			Annotations: map[string]string{"shared-annotation": ""},
		},
		{
			Synthesizer: apiv1.SynthesizerRef{Name: "synth2"},
			Annotations: map[string]string{"shared-annotation": "value"},
		},
	}
	err = cli.Create(ctx, sym)
	require.NoError(t, err)

	// Wait for compositions to be created
	comps := &apiv1.CompositionList{}
	testutil.Eventually(t, func() bool {
		cli.List(ctx, comps)
		return len(comps.Items) == 2
	})

	// Update symphony to remove annotation from synth2 and add it to synth1
	err = retry.RetryOnConflict(testutil.Backoff, func() error {
		cli.Get(ctx, client.ObjectKeyFromObject(sym), sym)
		sym.Spec.Variations = []apiv1.Variation{
			{
				Synthesizer: apiv1.SynthesizerRef{Name: "synth1"},
				Annotations: map[string]string{"shared-annotation": "value"},
			},
			{
				Synthesizer: apiv1.SynthesizerRef{Name: "synth2"},
				Annotations: map[string]string{"shared-annotation": ""},
			},
		}
		return cli.Update(ctx, sym)
	})
	require.NoError(t, err)

	// Prove the annotations were added/removed as expected
	testutil.Eventually(t, func() bool {
		cli.List(ctx, comps)

		var setOn1, setOn2 bool
		for _, comp := range comps.Items {
			if comp.GetAnnotations()["shared-annotation"] == "value" {
				switch comp.Spec.Synthesizer.Name {
				case "synth1":
					setOn1 = true
				case "synth2":
					setOn2 = true
				}
			}
		}
		if setOn1 && setOn2 {
			t.Fatalf("annotation should never be set on both compositions!")
		}
		return setOn1
	})
}

func TestResolveVariationDeps(t *testing.T) {
	compA := &apiv1.Composition{}
	compA.Name = "comp-a"
	compA.Namespace = "default"

	compB := &apiv1.Composition{}
	compB.Name = "comp-b"
	compB.Namespace = "ns-other"

	compBySynth := map[string]*apiv1.Composition{
		"synth-a": compA,
		"synth-b": compB,
	}

	tests := []struct {
		name            string
		varDeps         []apiv1.VariationDependency
		compBySynth     map[string]*apiv1.Composition
		expectedDeps    []apiv1.CompositionDependency
		expectedAllResv bool
	}{
		{
			name:            "empty deps",
			varDeps:         nil,
			compBySynth:     compBySynth,
			expectedDeps:    nil,
			expectedAllResv: true,
		},
		{
			name: "synthesizer resolved",
			varDeps: []apiv1.VariationDependency{
				{Synthesizer: "synth-a"},
			},
			compBySynth: compBySynth,
			expectedDeps: []apiv1.CompositionDependency{
				{Name: "comp-a", Namespace: "default"},
			},
			expectedAllResv: true,
		},
		{
			name: "synthesizer unresolved",
			varDeps: []apiv1.VariationDependency{
				{Synthesizer: "synth-missing"},
			},
			compBySynth:     compBySynth,
			expectedDeps:    nil,
			expectedAllResv: false,
		},
		{
			name: "unresolved synth blocks",
			varDeps: []apiv1.VariationDependency{
				{Synthesizer: "synth-missing"},
			},
			compBySynth:     compBySynth,
			expectedDeps:    nil,
			expectedAllResv: false,
		},
		{
			name: "dep with empty synthesizer is unresolved",
			varDeps: []apiv1.VariationDependency{
				{},
			},
			compBySynth:     compBySynth,
			expectedDeps:    nil,
			expectedAllResv: false,
		},
		{
			name: "partial synth resolution",
			varDeps: []apiv1.VariationDependency{
				{Synthesizer: "synth-a"},
				{Synthesizer: "synth-missing"},
				{Synthesizer: "synth-b"},
			},
			compBySynth: compBySynth,
			expectedDeps: []apiv1.CompositionDependency{
				{Name: "comp-a", Namespace: "default"},
				{Name: "comp-b", Namespace: "ns-other"},
			},
			expectedAllResv: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			deps, allResolved := resolveVariationDeps(tc.varDeps, tc.compBySynth)
			assert.Equal(t, tc.expectedAllResv, allResolved)
			assert.Equal(t, tc.expectedDeps, deps)
		})
	}
}

// TestSymphonyNoDependencyVariationsReconcileNormally proves that a symphony
// whose variations have no dependsOn creates compositions that get synthesized
// without any ordering constraints.
func TestSymphonyNoDependencyVariationsReconcileNormally(t *testing.T) {
	ctx := testutil.NewContext(t)
	mgr := testutil.NewManager(t)
	cli := mgr.GetClient()

	require.NoError(t, NewController(mgr.Manager))
	require.NoError(t, scheduling.NewController(mgr.Manager, 100, 2*time.Second, 0))
	require.NoError(t, composition.NewController(mgr.Manager, time.Minute, "default"))
	mgr.Start(t)

	// Create synthesizers
	synthA := &apiv1.Synthesizer{}
	synthA.Name = "synth-a"
	synthA.Namespace = "default"
	require.NoError(t, cli.Create(ctx, synthA))

	synthB := &apiv1.Synthesizer{}
	synthB.Name = "synth-b"
	synthB.Namespace = "default"
	require.NoError(t, cli.Create(ctx, synthB))

	// Create symphony with NO dependsOn
	sym := &apiv1.Symphony{}
	sym.Name = "test-no-deps"
	sym.Namespace = "default"
	sym.Spec.Variations = []apiv1.Variation{
		{Synthesizer: apiv1.SynthesizerRef{Name: "synth-a"}},
		{Synthesizer: apiv1.SynthesizerRef{Name: "synth-b"}},
	}
	require.NoError(t, cli.Create(ctx, sym))

	// Both compositions should be created
	testutil.Eventually(t, func() bool {
		comps := &apiv1.CompositionList{}
		cli.List(ctx, comps)
		return len(comps.Items) == 2
	})

	// Neither composition should have DependsOn
	comps := &apiv1.CompositionList{}
	require.NoError(t, cli.List(ctx, comps))
	for _, comp := range comps.Items {
		assert.Empty(t, comp.Spec.DependsOn, "composition %s should have no dependencies", comp.Name)
	}

	// Both compositions should eventually get an InFlightSynthesis (no blocking)
	testutil.Eventually(t, func() bool {
		comps := &apiv1.CompositionList{}
		cli.List(ctx, comps)
		for _, comp := range comps.Items {
			if comp.Status.InFlightSynthesis == nil {
				return false
			}
		}
		return len(comps.Items) == 2
	})
}

// TestSymphonyDependencyVariationsReconcileInOrder proves that when variation B
// depends on variation A (via synthesizer reference), comp-B is not synthesized
// until comp-A is marked as Ready.
func TestSymphonyDependencyVariationsReconcileInOrder(t *testing.T) {
	ctx := testutil.NewContext(t)
	mgr := testutil.NewManager(t)
	cli := mgr.GetClient()

	require.NoError(t, NewController(mgr.Manager))
	require.NoError(t, scheduling.NewController(mgr.Manager, 100, 2*time.Second, 0))
	require.NoError(t, composition.NewController(mgr.Manager, time.Minute, "default"))
	mgr.Start(t)

	// Create synthesizers
	synthA := &apiv1.Synthesizer{}
	synthA.Name = "synth-a"
	synthA.Namespace = "default"
	require.NoError(t, cli.Create(ctx, synthA))

	synthB := &apiv1.Synthesizer{}
	synthB.Name = "synth-b"
	synthB.Namespace = "default"
	require.NoError(t, cli.Create(ctx, synthB))

	// Create symphony: variation B depends on variation A
	sym := &apiv1.Symphony{}
	sym.Name = "test-dep-order"
	sym.Namespace = "default"
	sym.Spec.Variations = []apiv1.Variation{
		{Synthesizer: apiv1.SynthesizerRef{Name: "synth-a"}},
		{
			Synthesizer: apiv1.SynthesizerRef{Name: "synth-b"},
			DependsOn: []apiv1.VariationDependency{
				{Synthesizer: "synth-a"},
			},
		},
	}
	require.NoError(t, cli.Create(ctx, sym))

	// Wait for both compositions to be created
	testutil.Eventually(t, func() bool {
		comps := &apiv1.CompositionList{}
		cli.List(ctx, comps)
		return len(comps.Items) == 2
	})

	// Verify comp-b has DependsOn pointing to comp-a
	var compA, compB *apiv1.Composition
	comps := &apiv1.CompositionList{}
	require.NoError(t, cli.List(ctx, comps))
	for i := range comps.Items {
		switch comps.Items[i].Spec.Synthesizer.Name {
		case "synth-a":
			compA = &comps.Items[i]
		case "synth-b":
			compB = &comps.Items[i]
		}
	}
	require.NotNil(t, compA)
	require.NotNil(t, compB)
	require.Len(t, compB.Spec.DependsOn, 1)
	assert.Equal(t, compA.Name, compB.Spec.DependsOn[0].Name)
	assert.Equal(t, compA.Namespace, compB.Spec.DependsOn[0].Namespace)

	// comp-a should get an InFlightSynthesis (no deps)
	testutil.Eventually(t, func() bool {
		cli.Get(ctx, client.ObjectKeyFromObject(compA), compA)
		return compA.Status.InFlightSynthesis != nil
	})

	// comp-b should NOT have InFlightSynthesis yet (dependency not ready)
	cli.Get(ctx, client.ObjectKeyFromObject(compB), compB)
	assert.Nil(t, compB.Status.InFlightSynthesis, "comp-b should be blocked while comp-a is not ready")

	// Mark comp-a synthesis as complete and Ready
	err := retry.RetryOnConflict(testutil.Backoff, func() error {
		cli.Get(ctx, client.ObjectKeyFromObject(compA), compA)
		compA.Status.CurrentSynthesis = &apiv1.Synthesis{
			UUID:                          compA.Status.InFlightSynthesis.UUID,
			ObservedCompositionGeneration: compA.Generation,
			ObservedSynthesizerGeneration: synthA.Generation,
			Synthesized:                   ptr.To(metav1.Now()),
			Reconciled:                    ptr.To(metav1.Now()),
			Ready:                         ptr.To(metav1.Now()),
		}
		compA.Status.InFlightSynthesis = nil
		return cli.Status().Update(ctx, compA)
	})
	require.NoError(t, err)

	// Now comp-b should eventually get an InFlightSynthesis (dependency is ready)
	testutil.Eventually(t, func() bool {
		cli.Get(ctx, client.ObjectKeyFromObject(compB), compB)
		return compB.Status.InFlightSynthesis != nil
	})
}
