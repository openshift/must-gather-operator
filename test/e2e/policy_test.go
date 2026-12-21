//go:build osde2e

package osde2etests

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/onsi/gomega"
	api "github.com/openshift/must-gather-operator/api/v1alpha1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

func testPolicy(hosts ...string) *api.MustGatherPolicy {
	return &api.MustGatherPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: &api.MustGatherPolicySpec{
			UploadTargets: &api.UploadTargetPolicy{
				AllowedTypes: []api.UploadType{api.UploadTypeSFTP},
				SFTP:         &api.SFTPUploadTargetPolicy{AllowedHosts: hosts},
			},
		},
	}
}

func checkPolicyAdmission(t *testing.T, ctx context.Context, c client.Client) {
	hosts := make([]string, 33)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("host%d.invalid", i)
	}
	wrongName := testPolicy("allowed.invalid")
	wrongName.Name = "other"
	noPermission := testPolicy("allowed.invalid")
	noPermission.Spec.UploadTargets.AllowedTypes = nil
	http := testPolicy("allowed.invalid")
	http.Spec.UploadTargets = &api.UploadTargetPolicy{AllowedTypes: []api.UploadType{"HTTP"}}
	// The typed API omits empty slices, so explicitly send an empty array.
	emptyList := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.GroupVersion.String(), "kind": "MustGatherPolicy",
		"metadata": map[string]any{"name": "cluster"},
		"spec": map[string]any{"uploadTargets": map[string]any{
			"allowedTypes": []any{"SFTP"}, "sftp": map[string]any{"allowedHosts": []any{}},
		}},
	}}
	for _, tc := range []struct {
		name   string
		policy client.Object
		valid  bool
	}{
		{"addresses", testPolicy("allowed.invalid", "192.0.2.1", "2001:db8::1"), true},
		{"empty spec", &api.MustGatherPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}, Spec: &api.MustGatherPolicySpec{}}, true},
		{"32 hosts", testPolicy(hosts[:32]...), true},
		{"missing spec", &api.MustGatherPolicy{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}, false},
		{"wrong name", wrongName, false},
		{"missing permission", noPermission, false},
		{"unsupported type", http, false},
		{"empty list", emptyList, false},
		{"empty host", testPolicy(""), false},
		{"spaces", testPolicy(" "), false},
		{"duplicate", testPolicy("a.invalid", "a.invalid"), false},
		{"uppercase", testPolicy("A.invalid"), false},
		{"wildcard", testPolicy("*.invalid"), false},
		{"port", testPolicy("a.invalid:22"), false},
		{"long host", testPolicy(strings.Repeat("a", 254)), false},
		{"33 hosts", testPolicy(hosts...), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := c.Create(ctx, tc.policy, client.DryRunAll)
			if (tc.valid && err != nil) || (!tc.valid && !apierrors.IsInvalid(err)) {
				t.Fatalf("expected valid=%t, got %v", tc.valid, err)
			}
		})
	}
}

// TestUploadPolicy uses the cluster singleton. Only run on an isolated test cluster.
func TestUploadPolicy(t *testing.T) {
	if os.Getenv("MGO_TEST_POLICY") != "1" {
		t.Skip("set MGO_TEST_POLICY=1 on a disposable cluster")
	}
	g := gomega.NewWithT(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s := runtime.NewScheme()
	g.Expect(scheme.AddToScheme(s)).To(gomega.Succeed())
	g.Expect(api.AddToScheme(s)).To(gomega.Succeed())
	cfg, err := config.GetConfig()
	g.Expect(err).NotTo(gomega.HaveOccurred())
	c, err := client.New(cfg, client.Options{Scheme: s})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	p := testPolicy("other.invalid")
	err = c.Get(ctx, client.ObjectKeyFromObject(p), &api.MustGatherPolicy{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("requires an absent MustGatherPolicy, got %v", err)
	}
	requests := &api.MustGatherList{}
	g.Expect(c.List(ctx, requests)).To(gomega.Succeed())
	g.Expect(requests.Items).To(gomega.BeEmpty(), "requires a clean cluster without MustGather requests")
	checkPolicyAdmission(t, ctx, c)
	if t.Failed() {
		return
	}
	createTemporary := func(obj client.Object) {
		g.Expect(c.Create(ctx, obj)).To(gomega.Succeed())
		uid := obj.GetUID()
		t.Cleanup(func() {
			cleanup, done := context.WithTimeout(context.Background(), 90*time.Second)
			defer done()
			g.Expect(client.IgnoreNotFound(c.Delete(cleanup, obj, client.Preconditions{UID: &uid}))).To(gomega.Succeed())
			g.Eventually(func() bool {
				return apierrors.IsNotFound(c.Get(cleanup, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object)))
			}, 80*time.Second, time.Second).Should(gomega.BeTrue())
		})
	}
	createTemporary(p)
	p.Spec = testPolicy("allowed.invalid").Spec
	g.Expect(c.Update(ctx, p)).To(gomega.Succeed())
	g.Expect(p.Generation).To(gomega.Equal(int64(2)))
	ns := &core.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "mgo-policy-"}}
	createTemporary(ns)
	meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: ns.Name} }
	// Prevent collection and upload while inspecting Jobs.
	quota := &core.ResourceQuota{ObjectMeta: meta("no-pods"), Spec: core.ResourceQuotaSpec{Hard: core.ResourceList{core.ResourcePods: resource.MustParse("0")}}}
	g.Expect(c.Create(ctx, quota)).To(gomega.Succeed())
	g.Eventually(func() bool {
		if c.Get(ctx, client.ObjectKeyFromObject(quota), quota) != nil {
			return false
		}
		hard, ok := quota.Status.Hard[core.ResourcePods]
		return ok && hard.IsZero()
	}, time.Minute, time.Second).Should(gomega.BeTrue())
	for _, secret := range []*core.Secret{
		{ObjectMeta: meta("empty")},
		{ObjectMeta: meta("complete"), Data: map[string][]byte{"username": []byte("dummy"), "password": []byte("dummy")}},
	} {
		g.Expect(c.Create(ctx, secret)).To(gomega.Succeed())
	}
	for _, tc := range []struct{ name, host, secret, reason string }{
		{"denied", "blocked.invalid", "missing", "not permitted"},
		{"incomplete", "allowed.invalid", "empty", "username"},
		{"allowed", " allowed.invalid ", "complete", ""},
		{"gather-only", "", "", ""},
	} {
		mg := &api.MustGather{ObjectMeta: meta(tc.name)}
		if tc.host != "" {
			mg.Spec.UploadTarget = &api.UploadTargetSpec{
				Type: api.UploadTypeSFTP,
				SFTP: &api.SFTPSpec{
					CaseID: "12345678", Host: tc.host,
					CaseManagementAccountSecretRef: core.LocalObjectReference{Name: tc.secret},
				},
			}
			mg.Spec.ProxyConfig = &api.ProxySpec{HTTPProxy: "http://proxy.invalid:8080", HTTPSProxy: "http://proxy.invalid:8080"}
		}
		g.Expect(c.Create(ctx, mg)).To(gomega.Succeed())
		g.Expect(mg.Generation).To(gomega.Equal(int64(1)))
		key := client.ObjectKeyFromObject(mg)
		g.Eventually(func() bool {
			return c.Get(ctx, key, mg) == nil && mg.Status.ObservedGeneration != nil && *mg.Status.ObservedGeneration == mg.Generation
		}, time.Minute, time.Second).Should(gomega.BeTrue(), tc.name)
		if tc.host != "" {
			ref := mg.Status.InheritsPolicy
			g.Expect(ref).NotTo(gomega.BeNil())
			g.Expect(ref.UID).To(gomega.Equal(p.UID))
			g.Expect(ref.ObservedGeneration).To(gomega.HaveValue(gomega.Equal(p.Generation)))
		} else {
			g.Expect(mg.Status.InheritsPolicy).To(gomega.BeNil())
		}
		job := &batch.Job{}
		err := c.Get(ctx, key, job)
		if tc.reason != "" {
			g.Expect(mg.Status.Status).To(gomega.Equal("Failed"))
			g.Expect(mg.Status.Completed).To(gomega.BeTrue())
			g.Expect(mg.Status.Reason).To(gomega.ContainSubstring(tc.reason))
			g.Expect(apierrors.IsNotFound(err)).To(gomega.BeTrue())
			continue
		}
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(metav1.IsControlledBy(job, mg)).To(gomega.BeTrue())
		var upload *core.Container
		for i := range job.Spec.Template.Spec.Containers {
			container := &job.Spec.Template.Spec.Containers[i]
			if container.Name == "upload" {
				upload = container
			}
		}
		if tc.host == "" {
			g.Expect(upload).To(gomega.BeNil())
		} else {
			g.Expect(upload).NotTo(gomega.BeNil())
			g.Expect(upload.Env).To(gomega.ContainElements(
				core.EnvVar{Name: "host", Value: "allowed.invalid"},
				core.EnvVar{Name: "https_proxy", Value: "http://proxy.invalid:8080"},
			))
		}
	}
}
