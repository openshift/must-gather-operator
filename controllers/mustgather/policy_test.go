/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package mustgather

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	mustgatherv1 "github.com/openshift/must-gather-operator/api/v1"
	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1" //nolint:depguard // MustGatherPolicy is served only as v1alpha1.
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestEffectiveSFTPHost(t *testing.T) {
	tests := []struct {
		name string
		sftp *mustgatherv1.SFTPSpec
		want string
	}{
		{name: "nil_sftp", sftp: nil, want: defaultSFTPHost},
		{name: "nil_host", sftp: &mustgatherv1.SFTPSpec{}, want: defaultSFTPHost},
		{name: "empty_host", sftp: &mustgatherv1.SFTPSpec{Host: ptr.To("")}, want: defaultSFTPHost},
		{name: "whitespace_host", sftp: &mustgatherv1.SFTPSpec{Host: ptr.To("  ")}, want: defaultSFTPHost},
		{name: "trimmed_host", sftp: &mustgatherv1.SFTPSpec{Host: ptr.To("  sftp.example.com  ")}, want: "sftp.example.com"},
		{name: "custom_host", sftp: &mustgatherv1.SFTPSpec{Host: ptr.To("sftp.example.com")}, want: "sftp.example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := effectiveSFTPHost(tt.sftp); got != tt.want {
				t.Fatalf("effectiveSFTPHost() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestDefaultSFTPHostMatchesCRDDefault keeps defaultSFTPHost and the generated
// MustGather CRD host default from drifting. Kubebuilder markers cannot
// reference Go constants, so this is the CI coupling.
func TestDefaultSFTPHostMatchesCRDDefault(t *testing.T) {
	const want = "sftp.access.redhat.com"
	if defaultSFTPHost != want {
		t.Fatalf("defaultSFTPHost = %q, want %q (update SFTPSpec.Host +default and regenerate CRDs together)", defaultSFTPHost, want)
	}

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "../.."))
	crdPath := filepath.Join(repoRoot, "deploy/crds/operator.openshift.io_mustgathers.yaml")
	data, err := os.ReadFile(crdPath)
	if err != nil {
		t.Fatalf("read MustGather CRD: %v", err)
	}

	re := regexp.MustCompile(`(?m)^\s+host:\n\s+default:\s+(\S+)\n`)
	matches := re.FindAllStringSubmatch(string(data), -1)
	if len(matches) == 0 {
		t.Fatalf("no host default found in %s", crdPath)
	}
	for _, m := range matches {
		if got := m[1]; got != defaultSFTPHost {
			t.Fatalf("MustGather CRD host default = %q, want defaultSFTPHost %q in %s", got, defaultSFTPHost, crdPath)
		}
	}
}

func TestInheritedPolicyFrom(t *testing.T) {
	if got := inheritedPolicyFrom(nil); got != nil {
		t.Fatalf("inheritedPolicyFrom(nil) = %#v, want nil", got)
	}

	policy := &mustgatherv1alpha1.MustGatherPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            mustGatherPolicyName,
			Namespace:       "should-not-copy",
			UID:             types.UID("uid-1"),
			ResourceVersion: "42",
			Generation:      7,
		},
	}
	got := inheritedPolicyFrom(policy)
	if got == nil {
		t.Fatal("inheritedPolicyFrom() = nil")
	}
	if got.APIVersion != mustgatherv1alpha1.GroupVersion.String() || got.Kind != mustGatherPolicyKind ||
		got.Name != mustGatherPolicyName || got.UID != policy.UID || got.ResourceVersion != "42" {
		t.Fatalf("inheritedPolicyFrom() identity = %#v", got.ObjectReference)
	}
	if got.Namespace != "" || got.FieldPath != "" {
		t.Fatalf("inheritedPolicyFrom() copied namespace %q or fieldPath %q", got.Namespace, got.FieldPath)
	}
	if got.ObservedGeneration == nil || *got.ObservedGeneration != 7 {
		t.Fatalf("observedGeneration = %v, want 7", got.ObservedGeneration)
	}
}

func TestValidateSFTPHostAllowlist(t *testing.T) {
	policyWith := func(mut func(*mustgatherv1alpha1.MustGatherPolicy)) *mustgatherv1alpha1.MustGatherPolicy {
		p := &mustgatherv1alpha1.MustGatherPolicy{Spec: &mustgatherv1alpha1.MustGatherPolicySpec{}}
		mut(p)
		return p
	}

	tests := []struct {
		name        string
		policy      *mustgatherv1alpha1.MustGatherPolicy
		host        string
		wantErr     bool
		errContains string
	}{
		{
			name:    "nil_policy_allows",
			policy:  nil,
			host:    "sftp.example.com",
			wantErr: false,
		},
		{
			name:        "nil_spec_denies",
			policy:      &mustgatherv1alpha1.MustGatherPolicy{},
			host:        "sftp.example.com",
			wantErr:     true,
			errContains: "no upload destination is permitted",
		},
		{
			name:        "omitted_upload_targets_denies",
			policy:      policyWith(func(*mustgatherv1alpha1.MustGatherPolicy) {}),
			host:        "sftp.example.com",
			wantErr:     true,
			errContains: "no upload destination is permitted",
		},
		{
			name: "sftp_not_in_allowed_types",
			policy: policyWith(func(p *mustgatherv1alpha1.MustGatherPolicy) {
				p.Spec.UploadTargets = &mustgatherv1alpha1.UploadTargetPolicy{
					AllowedTypes: []mustgatherv1alpha1.UploadType{},
				}
			}),
			host:        defaultSFTPHost,
			wantErr:     true,
			errContains: "not listed in allowedTypes",
		},
		{
			name: "sftp_allowed_but_sftp_block_omitted",
			policy: policyWith(func(p *mustgatherv1alpha1.MustGatherPolicy) {
				p.Spec.UploadTargets = &mustgatherv1alpha1.UploadTargetPolicy{
					AllowedTypes: []mustgatherv1alpha1.UploadType{mustgatherv1alpha1.UploadTypeSFTP},
				}
			}),
			host:        defaultSFTPHost,
			wantErr:     true,
			errContains: "no SFTP hosts are permitted",
		},
		{
			name: "sftp_allowed_but_allowed_hosts_empty",
			policy: policyWith(func(p *mustgatherv1alpha1.MustGatherPolicy) {
				p.Spec.UploadTargets = &mustgatherv1alpha1.UploadTargetPolicy{
					AllowedTypes: []mustgatherv1alpha1.UploadType{mustgatherv1alpha1.UploadTypeSFTP},
					SFTP:         &mustgatherv1alpha1.SFTPUploadTargetPolicy{AllowedHosts: []string{}},
				}
			}),
			host:        defaultSFTPHost,
			wantErr:     true,
			errContains: "no SFTP hosts are permitted",
		},
		{
			name: "host_not_in_allowlist",
			policy: policyWith(func(p *mustgatherv1alpha1.MustGatherPolicy) {
				p.Spec.UploadTargets = &mustgatherv1alpha1.UploadTargetPolicy{
					AllowedTypes: []mustgatherv1alpha1.UploadType{mustgatherv1alpha1.UploadTypeSFTP},
					SFTP: &mustgatherv1alpha1.SFTPUploadTargetPolicy{
						AllowedHosts: []string{defaultSFTPHost},
					},
				}
			}),
			host:        "disallowed.sftp.example.com",
			wantErr:     true,
			errContains: "not in allowedHosts",
		},
		{
			name: "host_with_port_does_not_match_bare_host",
			policy: policyWith(func(p *mustgatherv1alpha1.MustGatherPolicy) {
				p.Spec.UploadTargets = &mustgatherv1alpha1.UploadTargetPolicy{
					AllowedTypes: []mustgatherv1alpha1.UploadType{mustgatherv1alpha1.UploadTypeSFTP},
					SFTP: &mustgatherv1alpha1.SFTPUploadTargetPolicy{
						AllowedHosts: []string{"sftp.example.com"},
					},
				}
			}),
			host:        "sftp.example.com:2222",
			wantErr:     true,
			errContains: "not in allowedHosts",
		},
		{
			name: "host_in_allowlist",
			policy: policyWith(func(p *mustgatherv1alpha1.MustGatherPolicy) {
				p.Spec.UploadTargets = &mustgatherv1alpha1.UploadTargetPolicy{
					AllowedTypes: []mustgatherv1alpha1.UploadType{mustgatherv1alpha1.UploadTypeSFTP},
					SFTP: &mustgatherv1alpha1.SFTPUploadTargetPolicy{
						AllowedHosts: []string{defaultSFTPHost, "sftp.example.com"},
					},
				}
			}),
			host:    "sftp.example.com",
			wantErr: false,
		},
		{
			name: "default_host_in_allowlist",
			policy: policyWith(func(p *mustgatherv1alpha1.MustGatherPolicy) {
				p.Spec.UploadTargets = &mustgatherv1alpha1.UploadTargetPolicy{
					AllowedTypes: []mustgatherv1alpha1.UploadType{mustgatherv1alpha1.UploadTypeSFTP},
					SFTP: &mustgatherv1alpha1.SFTPUploadTargetPolicy{
						AllowedHosts: []string{defaultSFTPHost},
					},
				}
			}),
			host:    defaultSFTPHost,
			wantErr: false,
		},
		{
			name: "exact_match_is_case_sensitive",
			policy: policyWith(func(p *mustgatherv1alpha1.MustGatherPolicy) {
				p.Spec.UploadTargets = &mustgatherv1alpha1.UploadTargetPolicy{
					AllowedTypes: []mustgatherv1alpha1.UploadType{mustgatherv1alpha1.UploadTypeSFTP},
					SFTP: &mustgatherv1alpha1.SFTPUploadTargetPolicy{
						AllowedHosts: []string{defaultSFTPHost},
					},
				}
			}),
			host:        "SFTP.ACCESS.REDHAT.COM",
			wantErr:     true,
			errContains: "not in allowedHosts",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSFTPHostAllowlist(tt.policy, tt.host)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("error %q does not contain %q", err.Error(), tt.errContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

type fakeGroupVersionLister struct {
	got  string
	list *metav1.APIResourceList
	err  error
}

func (f *fakeGroupVersionLister) ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error) {
	f.got = groupVersion
	return f.list, f.err
}

func TestMustGatherPolicyServed(t *testing.T) {
	policyResource := metav1.APIResource{Name: mustGatherPolicyResource, Kind: "MustGatherPolicy"}
	mustGatherResource := metav1.APIResource{Name: "mustgathers", Kind: "MustGather"}
	gv := mustgatherv1alpha1.GroupVersion.String()

	tests := []struct {
		name    string
		list    *metav1.APIResourceList
		err     error
		want    bool
		wantErr bool
	}{
		{
			name: "resource listed",
			list: &metav1.APIResourceList{
				GroupVersion: gv,
				APIResources: []metav1.APIResource{mustGatherResource, policyResource},
			},
			want: true,
		},
		{
			name: "group served without policy",
			list: &metav1.APIResourceList{
				GroupVersion: gv,
				APIResources: []metav1.APIResource{mustGatherResource, {Name: mustGatherPolicyResource + "/status"}},
			},
		},
		{name: "nil list"},
		{
			name: "missing group version",
			err:  apierrors.NewNotFound(schema.GroupResource{Group: "operator.openshift.io", Resource: "v1alpha1"}, ""),
		},
		{
			name:    "discovery failure",
			err:     fmt.Errorf("apiserver unavailable"),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lister := &fakeGroupVersionLister{list: tt.list, err: tt.err}
			got, err := mustGatherPolicyServed(lister)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("mustGatherPolicyServed() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("mustGatherPolicyServed() = %v, want %v", got, tt.want)
			}
			if lister.got != gv {
				t.Fatalf("discovered %q, want %q", lister.got, gv)
			}
		})
	}
}

func TestMapMustGatherPolicy(t *testing.T) {
	mgA := &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns-b"}}
	mgB := &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns-a"}}
	completed := &mustgatherv1.MustGather{
		ObjectMeta: metav1.ObjectMeta{Name: "done", Namespace: "ns-a"},
		Status:     &mustgatherv1.MustGatherStatus{Completed: ptr.To(true)},
	}
	// A request whose Job already exists is still enqueued; only completion filters.
	running := &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "running", Namespace: "ns-b"}}
	runningJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "running", Namespace: "ns-b"}}
	r := newTestReconciler(t, []client.Object{mgA, mgB, completed, running, runningJob}, interceptClient{})
	policy := &mustgatherv1alpha1.MustGatherPolicy{ObjectMeta: metav1.ObjectMeta{Name: mustGatherPolicyName}}

	got := r.mapMustGatherPolicy(context.Background(), policy)
	want := []reconcile.Request{
		{NamespacedName: types.NamespacedName{Name: "a", Namespace: "ns-a"}},
		{NamespacedName: types.NamespacedName{Name: "b", Namespace: "ns-b"}},
		{NamespacedName: types.NamespacedName{Name: "running", Namespace: "ns-b"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	if got := r.mapMustGatherPolicy(context.Background(), &mustgatherv1alpha1.MustGatherPolicy{ObjectMeta: metav1.ObjectMeta{Name: "other"}}); got != nil {
		t.Fatalf("other name: %#v", got)
	}
	if got := r.mapMustGatherPolicy(context.Background(), nil); got != nil {
		t.Fatalf("nil: %#v", got)
	}

	failing := newTestReconciler(t, []client.Object{mgA}, interceptClient{
		onList: func(context.Context, client.ObjectList, ...client.ListOption) error {
			return errors.New("list failed")
		},
	})
	if got := failing.mapMustGatherPolicy(context.Background(), policy); got != nil {
		t.Fatalf("list failure: %#v", got)
	}
}
