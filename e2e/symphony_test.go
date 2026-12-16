package e2e

import (
	"context"
	"testing"
	"time"

	flow "github.com/Azure/go-workflow"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiv1 "github.com/Azure/eno/api/v1"
	fw "github.com/Azure/eno/e2e/framework"
)

func TestSymphonyLifecycle(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	cli := fw.NewClient(t)

	synthName1 := fw.UniqueName("sym-synth-1")
	synthName2 := fw.UniqueName("sym-synth-2")
	symphonyName := fw.UniqueName("sym-test")
	cmName1 := fw.UniqueName("sym-cm-1")
	cmName2 := fw.UniqueName("sym-cm-2")

	cm1 := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: cmName1, Namespace: "default"},
		Data:       map[string]string{"source": "synth1"},
	}
	cm2 := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: cmName2, Namespace: "default"},
		Data:       map[string]string{"source": "synth2"},
	}

	synth1 := fw.NewMinimalSynthesizer(synthName1, fw.WithCommand(fw.ToCommand(cm1)))
	synth2 := fw.NewMinimalSynthesizer(synthName2, fw.WithCommand(fw.ToCommand(cm2)))

	symphony := fw.NewSymphony(symphonyName, "default", synthName1, synthName2)
	symphonyKey := types.NamespacedName{Name: symphonyName, Namespace: "default"}

	// -- Steps --

	createSynth1 := fw.CreateStep(t, "createSynth1", cli, synth1)

	createSynth2 := fw.CreateStep(t, "createSynth2", cli, synth2)

	createSymphony := fw.CreateStep(t, "createSymphony", cli, symphony)

	waitSymphonyReady := flow.Func("waitSymphonyReady", func(ctx context.Context) error {
		fw.WaitForSymphonyReady(t, ctx, cli, symphonyKey, 3*time.Minute)
		t.Log("symphony is ready")
		return nil
	})

	verifySymphonyExists := flow.Func("verifySymphonyExists", func(ctx context.Context) error {
		sym := &apiv1.Symphony{}
		err := cli.Get(ctx, symphonyKey, sym)
		require.NoError(t, err, "symphony should exist")
		t.Log("symphony exists")
		return nil
	})

	verifyCompositionsExist := flow.Func("verifyCompositionsExist", func(ctx context.Context) error {
		compList := &apiv1.CompositionList{}
		err := cli.List(ctx, compList, client.InNamespace("default"))
		require.NoError(t, err)
		count := 0
		for _, c := range compList.Items {
			for _, ref := range c.OwnerReferences {
				if ref.Name == symphonyName {
					count++
				}
			}
		}
		require.Equal(t, 2, count, "expected 2 compositions owned by symphony")
		t.Log("2 compositions exist")
		return nil
	})

	verifyResourceSlicesExist := flow.Func("verifyResourceSlicesExist", func(ctx context.Context) error {
		sliceList := &apiv1.ResourceSliceList{}
		err := cli.List(ctx, sliceList, client.InNamespace("default"))
		require.NoError(t, err)
		require.NotEmpty(t, sliceList.Items, "expected at least one ResourceSlice")
		t.Logf("%d ResourceSlice(s) exist", len(sliceList.Items))
		return nil
	})

	verifySynthesizersExist := flow.Func("verifySynthesizersExist", func(ctx context.Context) error {
		s1 := &apiv1.Synthesizer{}
		require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: synthName1}, s1), "synthesizer 1 should exist")
		s2 := &apiv1.Synthesizer{}
		require.NoError(t, cli.Get(ctx, types.NamespacedName{Name: synthName2}, s2), "synthesizer 2 should exist")
		t.Log("both synthesizers exist")
		return nil
	})

	verifyConfigMapsExist := flow.Func("verifyConfigMapsExist", func(ctx context.Context) error {
		cm1 := corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cmName1, Namespace: "default"},
		}
		cm2 := corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cmName2, Namespace: "default"},
		}
		fw.WaitForResourceExists(t, ctx, cli, &cm1, 30*time.Second)
		fw.WaitForResourceExists(t, ctx, cli, &cm2, 30*time.Second)
		t.Log("both ConfigMaps exist")
		return nil
	})

	deleteSymphony := fw.DeleteStep(t, "deleteSymphony", cli, symphony)

	verifyCleanup := flow.Func("verifyCleanup", func(ctx context.Context) error {
		// Symphony deletion orphans managed resources (by design), so the
		// ConfigMaps should still exist after the symphony and its
		// compositions are removed.
		fw.WaitForResourceDeleted(t, ctx, cli, symphony, 60*time.Second)
		t.Log("symphony is gone")

		cm1 := corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cmName1, Namespace: "default"},
		}
		cm2 := corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cmName2, Namespace: "default"},
		}
		fw.WaitForResourceExists(t, ctx, cli, &cm1, 30*time.Second)
		fw.WaitForResourceExists(t, ctx, cli, &cm2, 30*time.Second)
		t.Log("both ConfigMaps still exist (orphaned)")
		return nil
	})

	cleanupSynthesizers := fw.CleanupStep(t, "cleanupAll", cli, cm1, cm2, synth1, synth2)

	// -- Wire the DAG --
	// createSynth1 and createSynth2 run in parallel (no mutual dependency).

	w := new(flow.Workflow)
	w.Add(
		flow.Step(createSymphony).DependsOn(createSynth1, createSynth2),
		flow.Step(waitSymphonyReady).DependsOn(createSymphony),

		// Parallel verification — all depend on waitSymphonyReady
		flow.Step(verifySymphonyExists).DependsOn(waitSymphonyReady),
		flow.Step(verifyCompositionsExist).DependsOn(waitSymphonyReady),
		flow.Step(verifyResourceSlicesExist).DependsOn(waitSymphonyReady),
		flow.Step(verifySynthesizersExist).DependsOn(waitSymphonyReady),
		flow.Step(verifyConfigMapsExist).DependsOn(waitSymphonyReady),

		// deleteSymphony waits for all verifications
		flow.Step(deleteSymphony).DependsOn(verifySymphonyExists, verifyCompositionsExist, verifyResourceSlicesExist, verifySynthesizersExist, verifyConfigMapsExist),
		flow.Step(verifyCleanup).DependsOn(deleteSymphony),
		flow.Step(cleanupSynthesizers).DependsOn(verifyCleanup),
	)

	require.NoError(t, w.Do(ctx))
}

func TestDisableReconciliationExpiry(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	const (
		disableKey = "eno.azure.io/disable-reconciliation"
		untilKey   = "eno.azure.io/disable-reconciliation-until"
		triggerKey = "e2e.eno.azure.io/check-expiry"
	)
	cli := fw.NewClient(t)
	managed := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: fw.UniqueName("expiry-managed"), Namespace: "default"},
		Data:       map[string]string{"version": "initial"},
	}
	disabled := managed.DeepCopy()
	disabled.Name = fw.UniqueName("expiry-disabled")
	disabled.Annotations = map[string]string{disableKey: "true"}
	synth := fw.NewMinimalSynthesizer(fw.UniqueName("expiry-synth"), fw.WithCommand(fw.ToCommand(managed, disabled)))
	sym := fw.NewSymphony(fw.UniqueName("expiry-sym"), "default", synth.Name)
	var compKey client.ObjectKey
	var deadline time.Time

	waitForComposition := func(ctx context.Context, ready func(*apiv1.Composition) bool) error {
		return wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
			comp := &apiv1.Composition{}
			if err := cli.Get(ctx, compKey, comp); err != nil {
				return false, err
			}
			return ready(comp), nil
		})
	}

	checkAbsent := func(ctx context.Context, cm *corev1.ConfigMap) {
		t.Helper()
		err := cli.Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{})
		require.True(t, apierrors.IsNotFound(err), "expected ConfigMap %s to be absent, got %v", cm.Name, err)
	}

	createSynth := fw.CreateStep(t, "createSynthesizer", cli, synth)
	createSymphony := fw.CreateStep(t, "createSymphony", cli, sym)
	disable := flow.Func("disableComposition", func(ctx context.Context) error {
		fw.WaitForSymphonyReady(t, ctx, cli, client.ObjectKeyFromObject(sym), 3*time.Minute)
		waitForOutputData(t, ctx, cli, managed.Name, managed.Data)
		checkAbsent(ctx, disabled)

		comps := &apiv1.CompositionList{}
		require.NoError(t, cli.List(ctx, comps, client.InNamespace(sym.Namespace)))
		for i := range comps.Items {
			comp := &comps.Items[i]
			if metav1.IsControlledBy(comp, sym) {
				compKey = client.ObjectKeyFromObject(comp)
				break
			}
		}
		require.NotEmpty(t, compKey.Name)
		comp := &apiv1.Composition{}
		require.NoError(t, cli.Get(ctx, compKey, comp))
		before := comp.DeepCopy()
		metav1.SetMetaDataAnnotation(&comp.ObjectMeta, disableKey, "true")
		require.NoError(t, cli.Patch(ctx, comp, client.MergeFrom(before)))
		return waitForComposition(ctx, func(current *apiv1.Composition) bool {
			status := current.Status.DisableReconciliation
			return status != nil && status.Disabled && status.DisableUntil != nil && current.Annotations[untilKey] != ""
		})
	})

	verifyDisabled := flow.Func("verifyDisabledDuringResynthesis", func(ctx context.Context) error {
		fw.Cleanup(t, ctx, cli, managed.DeepCopy())
		comp := &apiv1.Composition{}
		require.NoError(t, cli.Get(ctx, compKey, comp))
		previous := comp.Status.GetCurrentSynthesisUUID()
		before := comp.DeepCopy()
		comp.ForceResynthesis()
		require.NoError(t, cli.Patch(ctx, comp, client.MergeFrom(before)))
		err := waitForComposition(ctx, func(current *apiv1.Composition) bool {
			syn := current.Status.CurrentSynthesis
			return syn != nil && syn.UUID != previous && syn.Ready != nil
		})
		require.NoError(t, err, "waiting for a new synthesis while reconciliation is disabled")
		checkAbsent(ctx, managed)
		checkAbsent(ctx, disabled)
		return nil
	})

	setExpiry := flow.Func("setShortExpiry", func(ctx context.Context) error {
		comp := &apiv1.Composition{}
		require.NoError(t, cli.Get(ctx, compKey, comp))
		before := comp.DeepCopy()
		deadline = time.Now().UTC().Add(30 * time.Second).Truncate(time.Second)
		comp.Annotations[untilKey] = deadline.Format(time.RFC3339)
		require.NoError(t, cli.Patch(ctx, comp, client.MergeFrom(before)))
		return waitForComposition(ctx, func(current *apiv1.Composition) bool {
			status := current.Status.DisableReconciliation
			return current.Annotations[disableKey] == "true" && current.Annotations[untilKey] == deadline.Format(time.RFC3339) && status != nil && status.Disabled && status.DisableUntil != nil && status.DisableUntil.Time.Equal(deadline)
		})
	})

	verifyExpiry := flow.Func("verifyExpiryOnNextReconcile", func(ctx context.Context) error {
		select {
		case <-time.After(time.Until(deadline)):
		case <-ctx.Done():
			return ctx.Err()
		}

		// Wake the Symphony controller without changing either disable annotation.
		comp := &apiv1.Composition{}
		require.NoError(t, cli.Get(ctx, compKey, comp))
		before := comp.DeepCopy()
		metav1.SetMetaDataAnnotation(&comp.ObjectMeta, triggerKey, "true")
		require.NoError(t, cli.Patch(ctx, comp, client.MergeFrom(before)))
		return waitForComposition(ctx, func(current *apiv1.Composition) bool {
			_, hasDisable := current.Annotations[disableKey]
			_, hasUntil := current.Annotations[untilKey]
			return !hasDisable && !hasUntil && current.Status.DisableReconciliation == nil && current.Annotations[triggerKey] == "true"
		})
	})

	verifyResumed := flow.Func("verifyOnlyManagedConfigMapResumes", func(ctx context.Context) error {
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(synth), synth))
		generation := synth.Generation
		managed.Data["version"] = "resumed"
		synth.Spec.Command = fw.ToCommand(managed, disabled)
		require.NoError(t, cli.Update(ctx, synth))
		fw.WaitForCompositionResynthesized(t, ctx, cli, compKey, generation, 3*time.Minute)
		waitForOutputData(t, ctx, cli, managed.Name, managed.Data)
		checkAbsent(ctx, disabled)
		return nil
	})

	cleanup := fw.CleanupStep(t, "cleanup", cli, sym, managed, disabled, synth)
	w := new(flow.Workflow)
	w.Add(
		flow.Step(createSymphony).DependsOn(createSynth),
		flow.Step(disable).DependsOn(createSymphony),
		flow.Step(verifyDisabled).DependsOn(disable),
		flow.Step(setExpiry).DependsOn(verifyDisabled),
		flow.Step(verifyExpiry).DependsOn(setExpiry),
		flow.Step(verifyResumed).DependsOn(verifyExpiry),
		flow.Step(cleanup).DependsOn(verifyResumed),
	)
	require.NoError(t, w.Do(ctx))
}
