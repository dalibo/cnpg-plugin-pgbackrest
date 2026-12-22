// SPDX-FileCopyrightText: 2026 Dalibo <contact@dalibo.com>
//
// SPDX-License-Identifier: Apache-2.0
package instance

import (
	"context"
	"testing"

	pgbackrestapi "github.com/dalibo/cnpg-i-pgbackrest/api/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testNamespace = "default"

func newStanzaFakeClient(t *testing.T, stanza *pgbackrestapi.Stanza) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	pgbackrestapi.AddKnownTypes(s)
	return fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&pgbackrestapi.Stanza{}).
		WithObjects(stanza).
		Build()
}

func TestIsStanzaCreated(t *testing.T) {
	cond := func(status metav1.ConditionStatus, gen int64) []metav1.Condition {
		return []metav1.Condition{{
			Type:               pgbackrestapi.ConditionStanzaCreated,
			Status:             status,
			ObservedGeneration: gen,
		}}
	}
	testCases := []struct {
		name       string
		generation int64
		conditions []metav1.Condition
		want       bool
	}{
		{name: "no condition", generation: 1, want: false},
		{name: "created for current generation", generation: 2, conditions: cond(metav1.ConditionTrue, 2), want: true},
		{name: "created for an older generation", generation: 3, conditions: cond(metav1.ConditionTrue, 2), want: false},
		{name: "condition false", generation: 2, conditions: cond(metav1.ConditionFalse, 2), want: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s := pgbackrestapi.Stanza{
				ObjectMeta: metav1.ObjectMeta{Generation: tc.generation},
				Status:     pgbackrestapi.StanzaStatus{Conditions: tc.conditions},
			}
			if got := s.IsStanzaCreated(); got != tc.want {
				t.Errorf("IsStanzaCreated() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMarkStanzaCreated(t *testing.T) {
	ctx := context.Background()
	stanza := &pgbackrestapi.Stanza{
		ObjectMeta: metav1.ObjectMeta{Name: "st", Namespace: testNamespace},
		Status: pgbackrestapi.StanzaStatus{
			Backups: pgbackrestapi.BackupsCount{Full: 3},
		},
	}
	c := newStanzaFakeClient(t, stanza)

	var current pgbackrestapi.Stanza
	if err := c.Get(ctx, client.ObjectKeyFromObject(stanza), &current); err != nil {
		t.Fatal(err)
	}
	if err := markStanzaCreated(ctx, c, &current, true); err != nil {
		t.Fatalf("markStanzaCreated() error: %v", err)
	}

	var got pgbackrestapi.Stanza
	if err := c.Get(ctx, client.ObjectKeyFromObject(stanza), &got); err != nil {
		t.Fatal(err)
	}
	if !got.IsStanzaCreated() {
		t.Errorf("expected stanza to be marked as created, conditions: %+v", got.Status.Conditions)
	}
	if r := meta.FindStatusCondition(got.Status.Conditions, pgbackrestapi.ConditionStanzaCreated).Reason; r != pgbackrestapi.ReasonStanzaCreated {
		t.Errorf("reason = %q, want %q", r, pgbackrestapi.ReasonStanzaCreated)
	}
	if got.Status.Backups.Full != 3 {
		t.Errorf("other status fields must be preserved, got backups %+v", got.Status.Backups)
	}
}

func TestMarkStanzaCreatedSkipsWhenSpecChanged(t *testing.T) {
	ctx := context.Background()
	stanza := &pgbackrestapi.Stanza{
		ObjectMeta: metav1.ObjectMeta{Name: "st", Namespace: testNamespace, Generation: 2},
	}
	c := newStanzaFakeClient(t, stanza)

	// the caller checked an older generation
	checked := stanza.DeepCopy()
	checked.Generation = 1
	if err := markStanzaCreated(ctx, c, checked, false); err != nil {
		t.Fatalf("markStanzaCreated() error: %v", err)
	}

	var got pgbackrestapi.Stanza
	if err := c.Get(ctx, client.ObjectKeyFromObject(stanza), &got); err != nil {
		t.Fatal(err)
	}
	if meta.FindStatusCondition(got.Status.Conditions, pgbackrestapi.ConditionStanzaCreated) != nil {
		t.Errorf("condition must not be set for a stale generation: %+v", got.Status.Conditions)
	}
}

func TestMarkStanzaCreatedReasons(t *testing.T) {
	testCases := []struct {
		name       string
		created    bool
		existing   []metav1.Condition
		wantReason string
	}{
		{name: "stanza created", created: true, wantReason: pgbackrestapi.ReasonStanzaCreated},
		{name: "stanza already exists", created: false, wantReason: pgbackrestapi.ReasonStanzaAlreadyExists},
		{
			name:    "stale condition is refreshed",
			created: false,
			existing: []metav1.Condition{{
				Type:               pgbackrestapi.ConditionStanzaCreated,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: 1,
				Reason:             pgbackrestapi.ReasonStanzaCreated,
				LastTransitionTime: metav1.Now(),
			}},
			wantReason: pgbackrestapi.ReasonStanzaAlreadyExists,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			stanza := &pgbackrestapi.Stanza{
				ObjectMeta: metav1.ObjectMeta{Name: "st", Namespace: testNamespace, Generation: 2},
				Status:     pgbackrestapi.StanzaStatus{Conditions: tc.existing},
			}
			c := newStanzaFakeClient(t, stanza)
			var current pgbackrestapi.Stanza
			if err := c.Get(ctx, client.ObjectKeyFromObject(stanza), &current); err != nil {
				t.Fatal(err)
			}
			if err := markStanzaCreated(ctx, c, &current, tc.created); err != nil {
				t.Fatalf("markStanzaCreated() error: %v", err)
			}
			var got pgbackrestapi.Stanza
			if err := c.Get(ctx, client.ObjectKeyFromObject(stanza), &got); err != nil {
				t.Fatal(err)
			}
			if !got.IsStanzaCreated() {
				t.Fatalf("expected stanza to be marked as created, conditions: %+v", got.Status.Conditions)
			}
			if len(got.Status.Conditions) != 1 {
				t.Errorf("expected exactly one condition, got %d", len(got.Status.Conditions))
			}
			cond := meta.FindStatusCondition(got.Status.Conditions, pgbackrestapi.ConditionStanzaCreated)
			if cond.Reason != tc.wantReason {
				t.Errorf("reason = %q, want %q", cond.Reason, tc.wantReason)
			}
			if cond.ObservedGeneration != got.Generation {
				t.Errorf("observedGeneration = %d, want %d", cond.ObservedGeneration, got.Generation)
			}
		})
	}
}

func TestMarkStanzaCreatedMissingStanza(t *testing.T) {
	ctx := context.Background()
	c := newStanzaFakeClient(t, &pgbackrestapi.Stanza{
		ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: testNamespace},
	})
	missing := &pgbackrestapi.Stanza{
		ObjectMeta: metav1.ObjectMeta{Name: "st", Namespace: testNamespace},
	}
	if err := markStanzaCreated(ctx, c, missing, true); err == nil {
		t.Error("expected an error when the stanza does not exist")
	}
}
