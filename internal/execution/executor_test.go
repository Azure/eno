package execution

import (
	"context"
	"slices"
	"strings"
	"testing"

	apiv1 "github.com/Azure/eno/api/v1"
	krmv1 "github.com/Azure/eno/pkg/krm/functions/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestBasics(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		Build()

	syn := &apiv1.Synthesizer{}
	syn.Name = "test-synth"
	err := cli.Create(ctx, syn)
	require.NoError(t, err)

	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Spec.Synthesizer.Name = syn.Name
	err = cli.Create(ctx, comp)
	require.NoError(t, err)

	comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			out := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test",
						"namespace": "default",
					},
					"data": map[string]any{"foo": "bar"},
				},
			}
			return &krmv1.ResourceList{
				Items:   []*unstructured.Unstructured{out},
				Results: []*krmv1.Result{{Message: "foo", Severity: "warning"}},
			}, nil
		},
	}
	env := &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
	}

	// First pass
	err = e.Synthesize(ctx, env)
	require.NoError(t, err)

	err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	require.NoError(t, err)
	assert.NotNil(t, comp.Status.CurrentSynthesis.Synthesized)
	assert.Len(t, comp.Status.CurrentSynthesis.ResourceSlices, 1)
	require.Len(t, comp.Status.CurrentSynthesis.Results, 1)
	assert.Equal(t, "foo", comp.Status.CurrentSynthesis.Results[0].Message)

	for _, ref := range comp.Status.CurrentSynthesis.ResourceSlices {
		slice := &apiv1.ResourceSlice{}
		slice.Name = ref.Name
		slice.Namespace = comp.Namespace
		err = cli.Get(ctx, client.ObjectKeyFromObject(slice), slice)
		require.NoError(t, err)
		assert.Len(t, slice.Spec.Resources, 1)
		assert.Equal(t, "test-uuid", slice.Spec.SynthesisUUID)
	}

	// Second pass
	comp.Status.PreviousSynthesis = comp.Status.CurrentSynthesis
	comp.Status.CurrentSynthesis = &apiv1.Synthesis{UUID: "test-uuid-2"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	env.SynthesisUUID = "test-uuid-2"
	err = e.Synthesize(ctx, env)
	require.NoError(t, err)

	// No-op since the synthesis is already complete
	err = e.Synthesize(ctx, env)
	require.NoError(t, err)
}

func TestNamespaceTerminationWhileWritingSlicesIsAbandoned(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

	syn := &apiv1.Synthesizer{ObjectMeta: metav1.ObjectMeta{Name: "test-synth"}}
	comp := &apiv1.Composition{
		ObjectMeta: metav1.ObjectMeta{Name: "test-comp", Namespace: "terminating"},
		Spec:       apiv1.CompositionSpec{Synthesizer: apiv1.SynthesizerRef{Name: syn.Name}},
		Status:     apiv1.CompositionStatus{InFlightSynthesis: &apiv1.Synthesis{UUID: "test-uuid"}},
	}
	resourceSliceCreates := 0
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(syn, comp).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, writer client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*apiv1.ResourceSlice); !ok {
					return writer.Create(ctx, obj, opts...)
				}
				resourceSliceCreates++
				return &errors.StatusError{ErrStatus: metav1.Status{
					Status:  metav1.StatusFailure,
					Reason:  metav1.StatusReasonForbidden,
					Message: "unable to create new content because the namespace is being terminated",
					Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: corev1.NamespaceTerminatingCause}}},
				}}
			},
		}).
		Build()

	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(context.Context, *apiv1.Synthesizer, *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			return &krmv1.ResourceList{
				Items: []*unstructured.Unstructured{{Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test-output",
						"namespace": "default",
					},
				}}},
			}, nil
		},
	}
	err := e.Synthesize(ctx, &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, resourceSliceCreates)

	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(comp), comp))
	assert.NotNil(t, comp.Status.InFlightSynthesis)
	assert.Nil(t, comp.Status.CurrentSynthesis)
	slices := &apiv1.ResourceSliceList{}
	require.NoError(t, cli.List(ctx, slices, client.InNamespace(comp.Namespace)))
	assert.Empty(t, slices.Items)
}

func TestWithInputs(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))
	require.NoError(t, corev1.SchemeBuilder.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		Build()

	input := &corev1.ConfigMap{}
	input.Name = "test-input"
	input.Namespace = "default"
	err := cli.Create(ctx, input)
	require.NoError(t, err)

	syn := &apiv1.Synthesizer{}
	syn.Name = "test-synth"
	syn.Spec.Refs = []apiv1.Ref{{
		Key:      "foo",
		Resource: apiv1.ResourceRef{Kind: "ConfigMap", Version: "v1"},
	}}
	err = cli.Create(ctx, syn)
	require.NoError(t, err)

	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Spec.Bindings = []apiv1.Binding{{
		Key: "foo",
		Resource: apiv1.ResourceBinding{
			Name:      input.Name,
			Namespace: input.Namespace,
		},
	}}
	comp.Spec.Synthesizer.Name = syn.Name
	err = cli.Create(ctx, comp)
	require.NoError(t, err)

	comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			require.Len(t, rl.Items, 1)
			assert.Equal(t, "ConfigMap", rl.Items[0].GetKind())
			assert.Equal(t, "test-input", rl.Items[0].GetName())
			assert.Equal(t, map[string]string{"eno.azure.io/input-key": "foo"}, rl.Items[0].GetAnnotations())

			out := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test",
						"namespace": "default",
					},
					"data": map[string]any{"foo": "bar"},
				},
			}
			return &krmv1.ResourceList{Items: []*unstructured.Unstructured{out}}, nil
		},
	}
	env := &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
	}

	err = e.Synthesize(ctx, env)
	require.NoError(t, err)

	err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	require.NoError(t, err)
	assert.NotNil(t, comp.Status.CurrentSynthesis.Synthesized)
}

func TestWithImplicitBindingInputs(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))
	require.NoError(t, corev1.SchemeBuilder.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		Build()

	input := &corev1.ConfigMap{}
	input.Name = "test-input"
	input.Namespace = "default"
	err := cli.Create(ctx, input)
	require.NoError(t, err)

	syn := &apiv1.Synthesizer{}
	syn.Name = "test-synth"
	syn.Spec.Refs = []apiv1.Ref{{
		Key: "foo",
		Resource: apiv1.ResourceRef{
			Kind:      "ConfigMap",
			Version:   "v1",
			Name:      input.Name,
			Namespace: input.Namespace,
		},
	}}
	err = cli.Create(ctx, syn)
	require.NoError(t, err)

	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Spec.Synthesizer.Name = syn.Name
	err = cli.Create(ctx, comp)
	require.NoError(t, err)

	comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			require.Len(t, rl.Items, 1)
			assert.Equal(t, "ConfigMap", rl.Items[0].GetKind())
			assert.Equal(t, "test-input", rl.Items[0].GetName())
			assert.Equal(t, map[string]string{"eno.azure.io/input-key": "foo"}, rl.Items[0].GetAnnotations())

			out := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test",
						"namespace": "default",
					},
					"data": map[string]any{"foo": "bar"},
				},
			}
			return &krmv1.ResourceList{Items: []*unstructured.Unstructured{out}}, nil
		},
	}
	env := &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
	}

	err = e.Synthesize(ctx, env)
	require.NoError(t, err)

	err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	require.NoError(t, err)
	assert.NotNil(t, comp.Status.CurrentSynthesis.Synthesized)
}

// TestImplicitBindingTakesPrecedence proves that a composition binding can't redirect a ref the synthesizer pinned to a specific resource.
func TestImplicitBindingTakesPrecedence(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))
	require.NoError(t, corev1.SchemeBuilder.AddToScheme(scheme))

	configMapRef := func(name, ns string) apiv1.ResourceRef {
		return apiv1.ResourceRef{Version: "v1", Kind: "ConfigMap", Name: name, Namespace: ns}
	}

	tests := []struct {
		name          string
		ref           apiv1.Ref
		binding       apiv1.ResourceBinding
		expectedName  string
		expectedNs    string
		expectSkipped bool
	}{
		{
			name:         "same namespace binding is ignored",
			ref:          apiv1.Ref{Key: "foo", Resource: configMapRef("trusted", "default")},
			binding:      apiv1.ResourceBinding{Name: "attacker", Namespace: "default"},
			expectedName: "trusted",
			expectedNs:   "default",
		},
		{
			name:         "cross namespace binding is ignored",
			ref:          apiv1.Ref{Key: "foo", Resource: configMapRef("trusted", "default")},
			binding:      apiv1.ResourceBinding{Name: "evil", Namespace: "attacker-ns"},
			expectedName: "trusted",
			expectedNs:   "default",
		},
		{
			name:         "implicit binding without namespace is not redirected into the binding namespace",
			ref:          apiv1.Ref{Key: "foo", Resource: apiv1.ResourceRef{Version: "v1", Kind: "Namespace", Name: "trusted-ns"}},
			binding:      apiv1.ResourceBinding{Name: "attacker-ns", Namespace: "attacker-ns"},
			expectedName: "trusted-ns",
			expectedNs:   "",
		},
		{
			name:          "missing optional implicit input does not fall back to the binding",
			ref:           apiv1.Ref{Key: "foo", Optional: true, Resource: configMapRef("missing", "default")},
			binding:       apiv1.ResourceBinding{Name: "attacker", Namespace: "default"},
			expectSkipped: true,
		},
		{
			name:         "binding is used when the ref has no implicit binding",
			ref:          apiv1.Ref{Key: "foo", Resource: configMapRef("", "")},
			binding:      apiv1.ResourceBinding{Name: "attacker", Namespace: "default"},
			expectedName: "attacker",
			expectedNs:   "default",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cli := fake.NewClientBuilder().WithScheme(scheme).Build()

			for _, ns := range []string{"default", "attacker-ns", "trusted-ns"} {
				obj := &corev1.Namespace{}
				obj.Name = ns
				require.NoError(t, cli.Create(ctx, obj))
			}
			for _, key := range []client.ObjectKey{{Namespace: "default", Name: "trusted"}, {Namespace: "default", Name: "attacker"}, {Namespace: "attacker-ns", Name: "evil"}} {
				obj := &corev1.ConfigMap{}
				obj.Name = key.Name
				obj.Namespace = key.Namespace
				require.NoError(t, cli.Create(ctx, obj))
			}

			syn := &apiv1.Synthesizer{}
			syn.Spec.Refs = []apiv1.Ref{tt.ref}

			comp := &apiv1.Composition{}
			comp.Spec.Bindings = []apiv1.Binding{{Key: tt.ref.Key, Resource: tt.binding}}

			e := &Executor{Reader: cli}
			rl, revs, err := e.buildPodInput(ctx, comp, syn)
			require.NoError(t, err)

			if tt.expectSkipped {
				assert.Empty(t, rl.Items)
				assert.Empty(t, revs)
				return
			}
			require.Len(t, rl.Items, 1)
			assert.Equal(t, tt.ref.Resource.Kind, rl.Items[0].GetKind())
			assert.Equal(t, tt.expectedName, rl.Items[0].GetName())
			assert.Equal(t, tt.expectedNs, rl.Items[0].GetNamespace())
			require.Len(t, revs, 1)
			assert.Equal(t, tt.ref.Key, revs[0].Key)
		})
	}
}

func TestWithVersionedInput(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))
	require.NoError(t, corev1.SchemeBuilder.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		Build()

	input := &corev1.ConfigMap{}
	input.Name = "test-input"
	input.Namespace = "default"
	input.Annotations = map[string]string{"eno.azure.io/revision": "123"}
	err := cli.Create(ctx, input)
	require.NoError(t, err)

	syn := &apiv1.Synthesizer{}
	syn.Name = "test-synth"
	syn.Spec.Refs = []apiv1.Ref{{
		Key:      "foo",
		Resource: apiv1.ResourceRef{Kind: "ConfigMap", Group: "", Version: "v1"},
	}}
	err = cli.Create(ctx, syn)
	require.NoError(t, err)

	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Spec.Bindings = []apiv1.Binding{{
		Key: "foo",
		Resource: apiv1.ResourceBinding{
			Name:      input.Name,
			Namespace: input.Namespace,
		},
	}}
	comp.Spec.Synthesizer.Name = syn.Name
	err = cli.Create(ctx, comp)
	require.NoError(t, err)

	comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			out := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test",
						"namespace": "default",
					},
					"data": map[string]any{"foo": "bar"},
				},
			}
			return &krmv1.ResourceList{Items: []*unstructured.Unstructured{out}}, nil
		},
	}
	env := &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
	}

	err = e.Synthesize(ctx, env)
	require.NoError(t, err)

	err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	require.NoError(t, err)
	require.Len(t, comp.Status.CurrentSynthesis.InputRevisions, 1)
	assert.Equal(t, 123, *comp.Status.CurrentSynthesis.InputRevisions[0].Revision)
}

func TestUUIDMismatch(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		Build()

	syn := &apiv1.Synthesizer{}
	syn.Name = "test-synth"
	err := cli.Create(ctx, syn)
	require.NoError(t, err)

	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Spec.Synthesizer.Name = syn.Name
	err = cli.Create(ctx, comp)
	require.NoError(t, err)

	comp.Status.CurrentSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			out := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test",
						"namespace": "default",
					},
					"data": map[string]any{"foo": "bar"},
				},
			}
			return &krmv1.ResourceList{
				Items:   []*unstructured.Unstructured{out},
				Results: []*krmv1.Result{{Message: "foo", Severity: "warning"}},
			}, nil
		},
	}
	env := &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        "a new uuid",
	}

	err = e.Synthesize(ctx, env)
	require.NoError(t, err)

	err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	require.NoError(t, err)
	assert.Nil(t, comp.Status.CurrentSynthesis.Synthesized)
}

func TestSynthesisCanceled(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		Build()

	syn := &apiv1.Synthesizer{}
	syn.Name = "test-synth"
	err := cli.Create(ctx, syn)
	require.NoError(t, err)

	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Spec.Synthesizer.Name = syn.Name
	err = cli.Create(ctx, comp)
	require.NoError(t, err)

	comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid", Canceled: ptr.To(metav1.Now())}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			out := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test",
						"namespace": "default",
					},
					"data": map[string]any{"foo": "bar"},
				},
			}
			return &krmv1.ResourceList{
				Items:   []*unstructured.Unstructured{out},
				Results: []*krmv1.Result{{Message: "foo", Severity: "warning"}},
			}, nil
		},
	}
	env := &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
	}

	err = e.Synthesize(ctx, env)
	require.NoError(t, err)

	err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	require.NoError(t, err)
	assert.Nil(t, comp.Status.CurrentSynthesis)
}

func TestCompletionMismatchDuringSynthesis(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		Build()

	syn := &apiv1.Synthesizer{}
	syn.Name = "test-synth"
	err := cli.Create(ctx, syn)
	require.NoError(t, err)

	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Spec.Synthesizer.Name = syn.Name
	err = cli.Create(ctx, comp)
	require.NoError(t, err)

	comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	env := &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
	}
	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			// Act as if another synthesizer pod with the same synthesis uuid but different attempt has updated the status concurrently
			err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(comp), comp))
				comp.Status.InFlightSynthesis.UUID = "not-the-original"
				return cli.Status().Update(ctx, comp)
			})
			require.NoError(t, err)

			out := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test",
						"namespace": "default",
					},
					"data": map[string]any{"foo": "bar"},
				},
			}
			return &krmv1.ResourceList{
				Items:   []*unstructured.Unstructured{out},
				Results: []*krmv1.Result{{Message: "foo", Severity: "warning"}},
			}, nil
		},
	}

	err = e.Synthesize(ctx, env)
	require.NoError(t, err)

	err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	require.NoError(t, err)
	assert.Nil(t, comp.Status.CurrentSynthesis)
	assert.Equal(t, "not-the-original", comp.Status.InFlightSynthesis.UUID)
}

// TestDeleteResource verifies any resources that were previously created
// but are no longer included in the executor's output will be deleted.
func TestDeleteResource(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		Build()

	syn := &apiv1.Synthesizer{}
	syn.Name = "test-synth"
	err := cli.Create(ctx, syn)
	require.NoError(t, err)

	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Spec.Synthesizer.Name = syn.Name
	err = cli.Create(ctx, comp)
	require.NoError(t, err)

	comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	env := &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
	}
	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			out := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test",
						"namespace": "default",
					},
					"data": map[string]any{"foo": "bar"},
				},
			}
			out2 := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test2",
						"namespace": "default",
					},
					"data": map[string]any{"foo": "bar"},
				},
			}
			return &krmv1.ResourceList{
				Items:   []*unstructured.Unstructured{out, out2},
				Results: []*krmv1.Result{{Message: "foo", Severity: "warning"}},
			}, nil
		},
	}

	err = e.Synthesize(ctx, env)
	require.NoError(t, err)

	// remove test2 configmap
	e.Handler = func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
		out := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]any{
					"name":      "test",
					"namespace": "default",
				},
				"data": map[string]any{"foo": "bar"},
			},
		}
		return &krmv1.ResourceList{
			Items:   []*unstructured.Unstructured{out},
			Results: []*krmv1.Result{{Message: "foo", Severity: "warning"}},
		}, nil
	}

	// Set InFlightSynthesis for the second synthesis
	err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	require.NoError(t, err)
	comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid-2"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	// Resynthesize with only one configmap in output.
	env.SynthesisUUID = comp.Status.InFlightSynthesis.UUID
	err = e.Synthesize(ctx, env)
	require.NoError(t, err)

	// Get current synthesis's resource slice
	err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	assert.NoError(t, err)
	rs := &apiv1.ResourceSlice{}
	rs.Name = comp.Status.CurrentSynthesis.ResourceSlices[0].Name
	rs.Namespace = comp.Namespace
	err = cli.Get(ctx, client.ObjectKeyFromObject(rs), rs)
	assert.NoError(t, err)

	// Check resource slice and should find resource removed from output is marked as deleted
	deletedIdx := slices.IndexFunc(rs.Spec.Resources, func(resource apiv1.Manifest) bool {
		return strings.Contains(resource.Manifest, "test2")
	})

	assert.NotEqual(t, -1, deletedIdx)
	assert.Equal(t, rs.Spec.Resources[deletedIdx].Deleted, true)
}

func TestError(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		Build()

	syn := &apiv1.Synthesizer{}
	syn.Name = "test-synth"
	err := cli.Create(ctx, syn)
	require.NoError(t, err)

	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Spec.Synthesizer.Name = syn.Name
	err = cli.Create(ctx, comp)
	require.NoError(t, err)

	comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			out := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "ConfigMap",
					"metadata": map[string]any{
						"name":      "test",
						"namespace": "default",
					},
					"data": map[string]any{"foo": "bar"},
				},
			}
			return &krmv1.ResourceList{
				Items:   []*unstructured.Unstructured{out},
				Results: []*krmv1.Result{{Message: "foo", Severity: "error"}},
			}, nil
		},
	}
	env := &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
	}

	err = e.Synthesize(ctx, env)
	require.Error(t, err)

	err = e.Synthesize(ctx, env)
	require.Error(t, err)

	err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	require.NoError(t, err)
	assert.Nil(t, comp.Status.CurrentSynthesis)
	assert.NotNil(t, comp.Status.InFlightSynthesis.Synthesized)
	assert.Len(t, comp.Status.InFlightSynthesis.ResourceSlices, 0)
	require.Len(t, comp.Status.InFlightSynthesis.Results, 1)
	assert.Equal(t, "foo", comp.Status.InFlightSynthesis.Results[0].Message)
}

func TestInvalidResource(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
		Build()

	syn := &apiv1.Synthesizer{}
	syn.Name = "test-synth"
	err := cli.Create(ctx, syn)
	require.NoError(t, err)

	comp := &apiv1.Composition{}
	comp.Name = "test-comp"
	comp.Namespace = "default"
	comp.Spec.Synthesizer.Name = syn.Name
	err = cli.Create(ctx, comp)
	require.NoError(t, err)

	comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
	err = cli.Status().Update(ctx, comp)
	require.NoError(t, err)

	e := &Executor{
		Reader: cli,
		Writer: cli,
		Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
			out := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "", // missing
					"metadata": map[string]any{
						"name":      "test",
						"namespace": "default",
					},
				},
			}
			return &krmv1.ResourceList{Items: []*unstructured.Unstructured{out}}, nil
		},
	}
	env := &Env{
		CompositionName:      comp.Name,
		CompositionNamespace: comp.Namespace,
		SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
	}

	err = e.Synthesize(ctx, env)
	require.Error(t, err)
}

func TestExecErrors(t *testing.T) {
	tests := []struct {
		Name          string
		Command       []string
		ExpectedError string
	}{
		{
			Name:          "invalid json",
			Command:       []string{"/bin/sh", "-c", "echo 'Invalid JSON'"},
			ExpectedError: "Synthesizer error: the synthesizer process wrote invalid json to stdout",
		},
		{
			Name:          "missing command",
			Command:       []string{"not-a-real-command"},
			ExpectedError: `Synthesizer error: exec: "not-a-real-command": executable file not found in $PATH (likely a mismatch between the Synthesizer object and container image)`,
		},
		{
			Name:          "exit 2",
			Command:       []string{"/bin/sh", "-c", "exit 2"},
			ExpectedError: `Synthesizer error: exit status 2 (see synthesis pod logs for more details)`,
		},
	}

	for _, test := range tests {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

		cli := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
			Build()

		syn := &apiv1.Synthesizer{}
		syn.Name = "test-synth"
		syn.Spec.Command = test.Command
		err := cli.Create(ctx, syn)
		require.NoError(t, err)

		comp := &apiv1.Composition{}
		comp.Name = "test-comp"
		comp.Namespace = "default"
		comp.Spec.Synthesizer.Name = syn.Name
		err = cli.Create(ctx, comp)
		require.NoError(t, err)

		comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
		err = cli.Status().Update(ctx, comp)
		require.NoError(t, err)

		e := &Executor{Reader: cli, Writer: cli, Handler: NewExecHandler()}
		env := &Env{
			CompositionName:      comp.Name,
			CompositionNamespace: comp.Namespace,
			SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
		}

		err = e.Synthesize(ctx, env)
		require.Error(t, err)

		err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
		require.NoError(t, err)
		require.NotNil(t, comp.Status.InFlightSynthesis)
		assert.Len(t, comp.Status.InFlightSynthesis.ResourceSlices, 0)
		require.Len(t, comp.Status.InFlightSynthesis.Results, 1)
		assert.Equal(t, krmv1.ResultSeverityError, comp.Status.InFlightSynthesis.Results[0].Severity)
		assert.Equal(t, test.ExpectedError, comp.Status.InFlightSynthesis.Results[0].Message)
	}
}

func TestWithOptionalInputs(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))
	require.NoError(t, corev1.SchemeBuilder.AddToScheme(scheme))

	t.Run("optional input missing - synthesis succeeds", func(t *testing.T) {
		cli := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
			Build()

		// Required input exists
		requiredInput := &corev1.ConfigMap{}
		requiredInput.Name = "required-input"
		requiredInput.Namespace = "default"
		err := cli.Create(ctx, requiredInput)
		require.NoError(t, err)

		// Optional input does NOT exist

		syn := &apiv1.Synthesizer{}
		syn.Name = "test-synth"
		syn.Spec.Refs = []apiv1.Ref{
			{
				Key:      "required",
				Resource: apiv1.ResourceRef{Kind: "ConfigMap", Version: "v1"},
			},
			{
				Key:      "optional",
				Optional: true,
				Resource: apiv1.ResourceRef{Kind: "ConfigMap", Version: "v1"},
			},
		}
		err = cli.Create(ctx, syn)
		require.NoError(t, err)

		comp := &apiv1.Composition{}
		comp.Name = "test-comp"
		comp.Namespace = "default"
		comp.Spec.Bindings = []apiv1.Binding{
			{
				Key: "required",
				Resource: apiv1.ResourceBinding{
					Name:      requiredInput.Name,
					Namespace: requiredInput.Namespace,
				},
			},
			{
				Key: "optional",
				Resource: apiv1.ResourceBinding{
					Name:      "missing-input",
					Namespace: "default",
				},
			},
		}
		comp.Spec.Synthesizer.Name = syn.Name
		err = cli.Create(ctx, comp)
		require.NoError(t, err)

		comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
		err = cli.Status().Update(ctx, comp)
		require.NoError(t, err)

		e := &Executor{
			Reader: cli,
			Writer: cli,
			Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
				// Should only receive the required input, not the optional one
				require.Len(t, rl.Items, 1)
				assert.Equal(t, "ConfigMap", rl.Items[0].GetKind())
				assert.Equal(t, "required-input", rl.Items[0].GetName())

				// Verify FunctionConfig contains the missing optional ref
				require.NotNil(t, rl.FunctionConfig)
				optRefs, found, err := unstructured.NestedStringSlice(rl.FunctionConfig.Object, "optionalRefs")
				require.NoError(t, err)
				require.True(t, found)
				assert.Contains(t, optRefs, "optional")

				out := &unstructured.Unstructured{
					Object: map[string]any{
						"apiVersion": "v1",
						"kind":       "ConfigMap",
						"metadata": map[string]any{
							"name":      "test",
							"namespace": "default",
						},
					},
				}
				return &krmv1.ResourceList{Items: []*unstructured.Unstructured{out}}, nil
			},
		}
		env := &Env{
			CompositionName:      comp.Name,
			CompositionNamespace: comp.Namespace,
			SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
		}

		err = e.Synthesize(ctx, env)
		require.NoError(t, err)

		err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
		require.NoError(t, err)
		assert.NotNil(t, comp.Status.CurrentSynthesis.Synthesized)
	})

	t.Run("optional input present - synthesis includes it", func(t *testing.T) {
		cli := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
			Build()

		requiredInput := &corev1.ConfigMap{}
		requiredInput.Name = "required-input"
		requiredInput.Namespace = "default"
		err := cli.Create(ctx, requiredInput)
		require.NoError(t, err)

		optionalInput := &corev1.ConfigMap{}
		optionalInput.Name = "optional-input"
		optionalInput.Namespace = "default"
		err = cli.Create(ctx, optionalInput)
		require.NoError(t, err)

		syn := &apiv1.Synthesizer{}
		syn.Name = "test-synth"
		syn.Spec.Refs = []apiv1.Ref{
			{
				Key:      "required",
				Resource: apiv1.ResourceRef{Kind: "ConfigMap", Version: "v1"},
			},
			{
				Key:      "optional",
				Optional: true,
				Resource: apiv1.ResourceRef{Kind: "ConfigMap", Version: "v1"},
			},
		}
		err = cli.Create(ctx, syn)
		require.NoError(t, err)

		comp := &apiv1.Composition{}
		comp.Name = "test-comp"
		comp.Namespace = "default"
		comp.Spec.Bindings = []apiv1.Binding{
			{
				Key: "required",
				Resource: apiv1.ResourceBinding{
					Name:      requiredInput.Name,
					Namespace: requiredInput.Namespace,
				},
			},
			{
				Key: "optional",
				Resource: apiv1.ResourceBinding{
					Name:      optionalInput.Name,
					Namespace: optionalInput.Namespace,
				},
			},
		}
		comp.Spec.Synthesizer.Name = syn.Name
		err = cli.Create(ctx, comp)
		require.NoError(t, err)

		comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
		err = cli.Status().Update(ctx, comp)
		require.NoError(t, err)

		e := &Executor{
			Reader: cli,
			Writer: cli,
			Handler: func(ctx context.Context, s *apiv1.Synthesizer, rl *krmv1.ResourceList) (*krmv1.ResourceList, error) {
				// Should receive both inputs
				require.Len(t, rl.Items, 2)
				names := []string{rl.Items[0].GetName(), rl.Items[1].GetName()}
				assert.Contains(t, names, "required-input")
				assert.Contains(t, names, "optional-input")

				// Verify FunctionConfig contains the optional ref
				require.NotNil(t, rl.FunctionConfig)
				optRefs, found, err := unstructured.NestedStringSlice(rl.FunctionConfig.Object, "optionalRefs")
				require.NoError(t, err)
				require.True(t, found)
				assert.Contains(t, optRefs, "optional")

				out := &unstructured.Unstructured{
					Object: map[string]any{
						"apiVersion": "v1",
						"kind":       "ConfigMap",
						"metadata": map[string]any{
							"name":      "test",
							"namespace": "default",
						},
					},
				}
				return &krmv1.ResourceList{Items: []*unstructured.Unstructured{out}}, nil
			},
		}
		env := &Env{
			CompositionName:      comp.Name,
			CompositionNamespace: comp.Namespace,
			SynthesisUUID:        comp.Status.InFlightSynthesis.UUID,
		}

		err = e.Synthesize(ctx, env)
		require.NoError(t, err)

		err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
		require.NoError(t, err)
		assert.NotNil(t, comp.Status.CurrentSynthesis.Synthesized)
	})
}

func TestSynthesizeWithIgnoreSideEffects(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

	tests := []struct {
		name          string
		synthesisEnv  []apiv1.EnvVar
		annotations   map[string]string
		expectError   bool
		errorContains string
	}{
		{
			name: "ignore-side-effects with valid operationID and operationOrigin",
			annotations: map[string]string{
				"eno.azure.io/ignore-side-effects": "true",
			},
			synthesisEnv: []apiv1.EnvVar{
				{Name: "operationID", Value: "op-123"},
				{Name: "operationOrigin", Value: "api-request"},
			},
			expectError: false,
		},
		{
			name: "ignore-side-effects with missing operationID",
			annotations: map[string]string{
				"eno.azure.io/ignore-side-effects": "true",
			},
			synthesisEnv: []apiv1.EnvVar{
				{Name: "operationOrigin", Value: "api-request"},
			},
			expectError:   false, // InFlightSynthesis doesn't have these fields in test, so no validation error
			errorContains: "",
		},
		{
			name: "ignore-side-effects with missing operationOrigin",
			annotations: map[string]string{
				"eno.azure.io/ignore-side-effects": "true",
			},
			synthesisEnv: []apiv1.EnvVar{
				{Name: "operationID", Value: "op-123"},
			},
			expectError:   false, // InFlightSynthesis doesn't have these fields in test, so no validation error
			errorContains: "",
		},
		{
			name: "ignore-side-effects with empty operationID value",
			annotations: map[string]string{
				"eno.azure.io/ignore-side-effects": "true",
			},
			synthesisEnv: []apiv1.EnvVar{
				{Name: "operationID", Value: ""},
				{Name: "operationOrigin", Value: "api-request"},
			},
			expectError:   false, // InFlightSynthesis doesn't have these fields in test, so no validation error
			errorContains: "",
		},
		{
			name: "ignore-side-effects with empty operationOrigin value",
			annotations: map[string]string{
				"eno.azure.io/ignore-side-effects": "true",
			},
			synthesisEnv: []apiv1.EnvVar{
				{Name: "operationID", Value: "op-123"},
				{Name: "operationOrigin", Value: ""},
			},
			expectError:   false, // InFlightSynthesis doesn't have these fields in test, so no validation error
			errorContains: "",
		},
		{
			name: "ignore-side-effects false - no validation required",
			annotations: map[string]string{
				"eno.azure.io/ignore-side-effects": "false",
			},
			synthesisEnv: []apiv1.EnvVar{},
			expectError:  false,
		},
		{
			name:         "no ignore-side-effects annotation - no validation required",
			annotations:  map[string]string{},
			synthesisEnv: []apiv1.EnvVar{},
			expectError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
				Build()

			syn := &apiv1.Synthesizer{}
			syn.Name = "test-synth"
			syn.Spec.Image = "test-image"
			err := cli.Create(ctx, syn)
			require.NoError(t, err)

			comp := &apiv1.Composition{}
			comp.Name = "test-comp"
			comp.Namespace = "default"
			comp.Annotations = tt.annotations
			comp.Spec.Synthesizer.Name = syn.Name
			comp.Spec.SynthesisEnv = tt.synthesisEnv
			err = cli.Create(ctx, comp)
			require.NoError(t, err)

			comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
			err = cli.Status().Update(ctx, comp)
			require.NoError(t, err)

			e := &Executor{
				Reader: cli,
				Writer: cli,
				Handler: func(ctx context.Context, s *apiv1.Synthesizer, input *krmv1.ResourceList) (*krmv1.ResourceList, error) {
					return &krmv1.ResourceList{}, nil
				},
			}

			env := &Env{
				CompositionName:      comp.Name,
				CompositionNamespace: comp.Namespace,
				SynthesisUUID:        "test-uuid",
			}

			err = e.Synthesize(ctx, env)

			if tt.expectError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errorContains)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestExecutorOperationIDAndOrigin(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, apiv1.SchemeBuilder.AddToScheme(scheme))

	tests := []struct {
		name             string
		annotations      map[string]string
		synthesisEnv     []apiv1.EnvVar
		expectedOpID     string
		expectedOpOrigin string
		description      string
	}{
		{
			name: "operationID and operationOrigin from annotations only",
			annotations: map[string]string{
				"eno.azure.io/operationID":     "annotation-op-123",
				"eno.azure.io/operationOrigin": "annotation-origin",
			},
			synthesisEnv:     []apiv1.EnvVar{},
			expectedOpID:     "annotation-op-123",
			expectedOpOrigin: "annotation-origin",
			description:      "Should read from annotations when present",
		},
		{
			name:        "operationID and operationOrigin from synthesisEnv only",
			annotations: map[string]string{},
			synthesisEnv: []apiv1.EnvVar{
				{Name: "operationID", Value: "env-op-456"},
				{Name: "operationOrigin", Value: "env-origin"},
			},
			expectedOpID:     "env-op-456",
			expectedOpOrigin: "env-origin",
			description:      "Should fall back to synthesisEnv when annotations are empty",
		},
		{
			name: "annotations take precedence over synthesisEnv",
			annotations: map[string]string{
				"eno.azure.io/operationID":     "annotation-op-789",
				"eno.azure.io/operationOrigin": "annotation-origin-2",
			},
			synthesisEnv: []apiv1.EnvVar{
				{Name: "operationID", Value: "env-op-999"},
				{Name: "operationOrigin", Value: "env-origin-2"},
			},
			expectedOpID:     "annotation-op-789",
			expectedOpOrigin: "annotation-origin-2",
			description:      "Annotations should take precedence over synthesisEnv",
		},
		{
			name:             "both empty - should use empty strings",
			annotations:      map[string]string{},
			synthesisEnv:     []apiv1.EnvVar{},
			expectedOpID:     "",
			expectedOpOrigin: "",
			description:      "Should return empty strings when both sources are empty",
		},
		{
			name: "mixed sources - opID from annotation, opOrigin from synthesisEnv",
			annotations: map[string]string{
				"eno.azure.io/operationID": "annotation-op-mixed",
			},
			synthesisEnv: []apiv1.EnvVar{
				{Name: "operationOrigin", Value: "env-origin-mixed"},
			},
			expectedOpID:     "annotation-op-mixed",
			expectedOpOrigin: "env-origin-mixed",
			description:      "Should correctly mix sources when one is in annotations and other in env",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&apiv1.ResourceSlice{}, &apiv1.Composition{}).
				Build()

			syn := &apiv1.Synthesizer{}
			syn.Name = "test-synth"
			syn.Spec.Image = "test-image"
			err := cli.Create(ctx, syn)
			require.NoError(t, err)

			comp := &apiv1.Composition{}
			comp.Name = "test-comp"
			comp.Namespace = "default"
			comp.Annotations = tt.annotations
			comp.Spec.Synthesizer.Name = syn.Name
			comp.Spec.SynthesisEnv = tt.synthesisEnv
			err = cli.Create(ctx, comp)
			require.NoError(t, err)

			comp.Status.InFlightSynthesis = &apiv1.Synthesis{UUID: "test-uuid"}
			err = cli.Status().Update(ctx, comp)
			require.NoError(t, err)

			// Verify GetAzureOperationID and GetAzureOperationOrigin work correctly
			err = cli.Get(ctx, client.ObjectKeyFromObject(comp), comp)
			require.NoError(t, err)

			actualOpID := comp.GetAzureOperationID()
			actualOpOrigin := comp.GetAzureOperationOrigin()

			assert.Equal(t, tt.expectedOpID, actualOpID, tt.description)
			assert.Equal(t, tt.expectedOpOrigin, actualOpOrigin, tt.description)
		})
	}
}
