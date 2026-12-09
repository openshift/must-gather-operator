//go:build e2e
// +build e2e

package e2e

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	mustgatherv1 "github.com/openshift/must-gather-operator/api/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	verifierImageEnv       = "SFTP_VERIFIER_IMAGE"
	verifierRequiredEnv    = "SFTP_VERIFIER_REQUIRED"
	expectedUploadImageEnv = "SFTP_EXPECTED_UPLOAD_IMAGE"
	verifierSpecLabel      = "SFTPArtifact"
	fixtureContainer       = "sftp-fixture"
	verifierContainer      = "sftp-verify"
	fixturePort            = 2222
	fixtureUsername        = "b02-fixture"
	fixtureCaseID          = "396001"
	fixtureMember          = "b02-attempt"
	sourceFixtureContent   = "B-02 read-only PVC fixture\n"
	nativeUploader         = "/usr/local/bin/must-gather-operator"
)

const (
	imageRepositoryComponent = `[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*`
	registryComponent        = `[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?`
	imageRegistry            = `(?:` + registryComponent + `(?:\.` + registryComponent + `)*|\[[A-Fa-f0-9:]*:[A-Fa-f0-9:]+\])`
	sha256Digest             = `sha256:[a-f0-9]{64}`
)

var digestPinnedImage = regexp.MustCompile(`^(?:` + imageRegistry + `(?::[0-9]+)?/)?` +
	imageRepositoryComponent + `(?:/` + imageRepositoryComponent + `)*(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?@` + sha256Digest + `$`)

func registerSFTPVerifierSpecs() {
	ginkgo.DescribeTable("verifies exact SFTP artifacts on a retaining fixture",
		ginkgo.Label(verifierSpecLabel),
		func(sourcePVC bool, fixtureMode string) {
			image := strings.TrimSpace(os.Getenv(verifierImageEnv))
			if image == "" {
				ginkgo.Skip("set " + verifierImageEnv + " to run the retaining fixture")
			}
			Expect(operatorImage).To(Equal(strings.TrimSpace(os.Getenv(expectedUploadImageEnv))),
				"deploy the candidate image as OPERATOR_IMAGE before running the retaining fixture")

			name := fmt.Sprintf("mg396-%d", time.Now().UnixNano())
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
				Data: map[string][]byte{
					"username": []byte(fixtureUsername),
					"password": []byte(rand.Text()),
				},
			}
			Expect(nonAdminClient.Create(testCtx, secret)).To(Succeed())
			// The ordered suite removes non-admin RBAC before the final deferred cleanup.
			ginkgo.DeferCleanup(func() error { return client.IgnoreNotFound(adminClient.Delete(testCtx, secret)) })

			server := startRetainingFixture(name, image, fixtureMode)
			host := fmt.Sprintf("%s.%s.svc:%d", name, ns.Name, fixturePort)
			options := &MustGatherCROptions{
				UploadTarget: &UploadTargetOptions{
					CaseID: fixtureCaseID, Host: host, SecretName: name, InternalUser: sourcePVC,
				},
			}
			member, content := "must-gather/"+fixtureMember, ""
			if sourcePVC {
				seedVerifierPVC(name, image)
				options.Obfuscate = &ObfuscateOptions{
					Enabled: true, Source: &ObfuscateSourceOptions{ClaimName: name},
				}
				member, content = "must-gather-upload/cleaned/"+fixtureMember, sourceFixtureContent
			} else {
				options.GatherSpec = &mustgatherv1.GatherSpec{
					Command: []string{"/bin/bash", "-c"},
					Args:    []string{`printf '%s\n' "$HOSTNAME" > /must-gather/b02-attempt`},
				}
			}

			mg := createMustGatherCR(name, ns.Name, serviceAccount, true, options)
			ginkgo.DeferCleanup(func() error { return client.IgnoreNotFound(adminClient.Delete(testCtx, mg)) })
			key := client.ObjectKeyFromObject(mg)
			var job batchv1.Job
			Eventually(func(g Gomega) {
				g.Expect(nonAdminClient.Get(testCtx, key, &job)).To(Succeed())
				g.Expect(metav1.IsControlledBy(&job, mg)).To(BeTrue())
				g.Expect(job.Status.Succeeded).To(BeNumerically(">", 0))
			}).WithTimeout(5 * time.Minute).WithPolling(3 * time.Second).Should(Succeed())
			pod, upload, filename := expectLiveUploadAcknowledged(&job, mg, fixtureCaseID)
			expectNativeUploadCommand(upload, sourcePVC)
			Eventually(func(g Gomega) {
				g.Expect(nonAdminClient.Get(testCtx, key, mg)).To(Succeed())
				g.Expect(mg.Status).NotTo(BeNil())
				g.Expect(ptr.Deref(mg.Status.Completed, false)).To(BeTrue())
				g.Expect(ptr.Deref(mg.Status.Status, "")).To(Equal("Completed"))
			}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).Should(Succeed())
			remote := fixtureCaseID + "_" + filename
			if sourcePVC {
				expectReadOnlySourcePVC(pod, name)
				remote = fixtureUsername + "/" + remote
			} else {
				content = pod.Name + "\n"
			}

			logs, err := getContainerLogs(ns.Name, server.Name, fixtureContainer)
			Expect(err).NotTo(HaveOccurred())
			completedGeneration := 1
			if fixtureMode == "retry" {
				Expect(job.Status.Failed).To(BeNumerically(">", 0))
				Expect(logs).To(ContainSubstring(fmt.Sprintf("rejected generation 1 for %q", "/"+remote)))
				completedGeneration = 2
			}
			Expect(logs).To(ContainSubstring(fmt.Sprintf("completed generation %d for %q", completedGeneration, "/"+remote)))
			verifyRetainedArtifact(name, image, host, remote, member, content, &job, pod, upload, fixtureMode == "stale")
		},
		ginkgo.Entry("after a gather retry with reused path", false, "retry"),
		ginkgo.Entry("after a read-only source PVC retry with an internal-user path", true, "retry"),
		ginkgo.Entry("rejects a stale archive despite an acknowledged upload", false, "stale"),
	)
}

func expectNativeUploadCommand(upload corev1.Container, sourcePVC bool) {
	ginkgo.GinkgoHelper()
	if sourcePVC {
		Expect(upload.Command).To(Equal([]string{nativeUploader}))
		Expect(upload.Args).NotTo(BeEmpty())
		Expect(upload.Args[0]).To(Equal("upload"))
		return
	}
	Expect(upload.Command).To(HaveLen(4))
	Expect(upload.Command[:2]).To(Equal([]string{"/bin/bash", "-c"}))
	Expect(upload.Command[2]).To(And(ContainSubstring("/must-gather/.gather-success"), ContainSubstring(`exec "$@"`)))
	Expect(upload.Command[3]).To(Equal("--"))
	Expect(len(upload.Args)).To(BeNumerically(">=", 2))
	Expect(upload.Args[:2]).To(Equal([]string{nativeUploader, "upload"}))
}

func expectReadOnlySourcePVC(pod *corev1.Pod, claimName string) {
	ginkgo.GinkgoHelper()
	Expect(pod.Spec.Volumes).To(ContainElement(And(
		HaveField("Name", outputVolumeName),
		HaveField("PersistentVolumeClaim", HaveValue(And(
			HaveField("ClaimName", claimName), HaveField("ReadOnly", true),
		))),
	)), "successful attempt must use the seeded PVC in read-only mode")
	Expect(pod.Spec.Volumes).To(ContainElement(And(
		HaveField("Name", uploadVolumeName), HaveField("EmptyDir", Not(BeNil())),
	)), "upload staging must use its own writable volume")
	Expect(pod.Spec.Containers).To(ContainElement(And(
		HaveField("Name", uploadContainerName),
		HaveField("VolumeMounts", ContainElement(And(
			HaveField("Name", outputVolumeName), HaveField("ReadOnly", true),
		))),
	)), "upload container must mount the source read-only")
	Expect(pod.Spec.Containers).NotTo(ContainElement(HaveField("Name", gatherContainerName)))
}

func expectLiveUploadAcknowledged(job *batchv1.Job, owner client.Object, caseID string) (*corev1.Pod, corev1.Container, string) {
	ginkgo.GinkgoHelper()
	Expect(metav1.IsControlledBy(job, owner)).To(BeTrue())
	Expect(job.Status.Succeeded).To(BeNumerically(">", 0))
	containers := job.Spec.Template.Spec.Containers
	uploadIndex := slices.IndexFunc(containers, func(container corev1.Container) bool { return container.Name == uploadContainerName })
	Expect(uploadIndex).To(BeNumerically(">=", 0), "Job must have an upload container")
	upload := containers[uploadIndex]
	expectedImage := strings.TrimSpace(os.Getenv(expectedUploadImageEnv))
	if expectedImage != "" {
		Expect(upload.Image).To(Equal(expectedImage), "the Job must use the pinned candidate upload image")
	}
	Expect(upload.Env).To(ContainElement(corev1.EnvVar{Name: "caseid", Value: caseID}))
	prefixIndex := slices.IndexFunc(upload.Env, func(env corev1.EnvVar) bool { return env.Name == "FILENAME_PREFIX" })
	Expect(prefixIndex).To(BeNumerically(">=", 0), "upload container must record the archive prefix")
	prefix := upload.Env[prefixIndex].Value
	Expect(prefix).NotTo(BeEmpty())
	Expect(strings.ContainsAny(prefix, "/\\\r\n")).To(BeFalse())
	filename := prefix + ".tar.gz"
	var successful *corev1.Pod
	var uploadImageID string
	Eventually(func(g Gomega) {
		var pods corev1.PodList
		g.Expect(nonAdminClient.List(testCtx, &pods, client.InNamespace(job.Namespace),
			client.MatchingLabels{jobNameLabelKey: job.Name})).To(Succeed())
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.Status.Phase != corev1.PodSucceeded || !metav1.IsControlledBy(pod, job) {
				continue
			}
			for _, status := range pod.Status.ContainerStatuses {
				if status.Name == uploadContainerName && status.State.Terminated != nil && status.State.Terminated.ExitCode == 0 {
					successful = pod
					uploadImageID = status.ImageID
					return
				}
			}
		}
		g.Expect(successful).NotTo(BeNil(), "wait for this Job's successful upload container")
	}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
	if expectedImage != "" {
		Expect(successful.Spec.Containers).To(ContainElement(And(
			HaveField("Name", uploadContainerName), HaveField("Image", expectedImage),
		)), "the successful Pod must use the pinned candidate upload image")
		Expect(uploadImageID).To(MatchRegexp(`(?:^|[@/])`+sha256Digest+`$`),
			"the successful upload container must report a runtime image digest")
	}
	ginkgo.GinkgoWriter.Printf("Job UID %s, successful upload Pod UID %s, upload image %s (runtime image ID %s)\n",
		job.UID, successful.UID, upload.Image, uploadImageID)
	output, err := getContainerLogs(job.Namespace, successful.Name, uploadContainerName)
	Expect(err).NotTo(HaveOccurred())
	receipt := fmt.Sprintf("Successfully uploaded %q for case %s.", filename, caseID)
	Expect(strings.Split(output, "\n")).To(ContainElement(receipt), "successful Pod must report acknowledged native upload")
	return successful, upload, filename
}

func startRetainingFixture(name, image, mode string) *corev1.Pod {
	ginkgo.GinkgoHelper()
	server := verifierPod(ns.Name, name, image, fixtureContainer, "/usr/local/bin/sftp-fixture")
	container := &server.Spec.Containers[0]
	container.Env = append(fixtureCredentials(name), corev1.EnvVar{Name: "SFTP_FIXTURE_MODE", Value: mode})
	container.Ports = []corev1.ContainerPort{{ContainerPort: fixturePort}}
	container.ReadinessProbe = &corev1.Probe{
		ProbeHandler:  corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(fixturePort)}},
		PeriodSeconds: 1,
	}
	server.Labels = map[string]string{"mg396-sftp-fixture": name}
	Expect(nonAdminClient.Create(testCtx, server)).To(Succeed())
	ginkgo.DeferCleanup(func() error { return client.IgnoreNotFound(adminClient.Delete(testCtx, server)) })
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
		Spec: corev1.ServiceSpec{
			Selector: server.Labels,
			Ports:    []corev1.ServicePort{{Name: "sftp", Port: fixturePort}},
		},
	}
	Expect(adminClient.Create(testCtx, service)).To(Succeed())
	ginkgo.DeferCleanup(func() error { return client.IgnoreNotFound(adminClient.Delete(testCtx, service)) })
	Eventually(func(g Gomega) {
		var endpoints discoveryv1.EndpointSliceList
		g.Expect(adminClient.List(testCtx, &endpoints, client.InNamespace(ns.Name),
			client.MatchingLabels{discoveryv1.LabelServiceName: name})).To(Succeed())
		ready := slices.ContainsFunc(endpoints.Items, func(slice discoveryv1.EndpointSlice) bool {
			return slices.ContainsFunc(slice.Endpoints, func(endpoint discoveryv1.Endpoint) bool {
				return endpoint.TargetRef != nil && endpoint.TargetRef.UID == server.UID &&
					ptr.Deref(endpoint.Conditions.Ready, false)
			})
		})
		g.Expect(ready).To(BeTrue(), "fixture Service must have a ready endpoint before preflight")
	}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
	return server
}

func seedVerifierPVC(name, image string) {
	ginkgo.GinkgoHelper()
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
	Expect(nonAdminClient.Create(testCtx, pvc)).To(Succeed())
	ginkgo.DeferCleanup(func() error { return client.IgnoreNotFound(adminClient.Delete(testCtx, pvc)) })
	seed := verifierPod(ns.Name, name+"-seed", image, "seed", "/bin/sh", "-c",
		`umask 022; printf '%s' "$FIXTURE_CONTENT" > /fixture/b02-attempt`)
	seed.Spec.Volumes = []corev1.Volume{{
		Name: "fixture", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}},
	}}
	seed.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "fixture", MountPath: "/fixture"}}
	seed.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "FIXTURE_CONTENT", Value: sourceFixtureContent}}
	Expect(nonAdminClient.Create(testCtx, seed)).To(Succeed())
	ginkgo.DeferCleanup(func() error { return client.IgnoreNotFound(adminClient.Delete(testCtx, seed)) })
	Expect(waitForVerifierPod(seed)).To(Equal(corev1.PodSucceeded), "source PVC fixture must be populated")
}

func verifyRetainedArtifact(name, image, host, remote, member, content string, job *batchv1.Job, attempt *corev1.Pod, upload corev1.Container, expectStale bool) {
	ginkgo.GinkgoHelper()
	pod := verifierPod(ns.Name, name+"-verify", image, verifierContainer, "/usr/local/bin/sftp-verify")
	pod.Name = ""
	pod.GenerateName = name + "-verify-"
	container := &pod.Spec.Containers[0]
	container.Env = append(fixtureCredentials(name),
		corev1.EnvVar{Name: "SFTP_HOST", Value: host},
		corev1.EnvVar{Name: "SFTP_REMOTE_PATH", Value: remote},
		corev1.EnvVar{Name: "SFTP_MAX_BYTES", Value: "1048576"},
		corev1.EnvVar{Name: "SFTP_EXPECTED_MEMBER", Value: member},
		corev1.EnvVar{Name: "SFTP_EXPECTED_CONTENT", Value: content})
	if os.Getenv("SFTP_FIPS") == "1" {
		container.Env = append(container.Env, corev1.EnvVar{Name: "SFTP_FIPS", Value: "1"})
	}
	for _, env := range upload.Env {
		switch env.Name {
		case "http_proxy", "https_proxy", "no_proxy":
			container.Env = append(container.Env, env)
		}
	}
	for _, arg := range upload.Args {
		if file, configured := strings.CutPrefix(arg, "--trusted-ca-bundle="); configured {
			container.Env = append(container.Env, corev1.EnvVar{Name: "SFTP_PROXY_CA", Value: file})
			for _, mount := range upload.VolumeMounts {
				if mount.Name == trustedCAVolumeNameE2E {
					container.VolumeMounts = append(container.VolumeMounts, mount)
				}
			}
			for _, volume := range job.Spec.Template.Spec.Volumes {
				if volume.Name == trustedCAVolumeNameE2E {
					pod.Spec.Volumes = append(pod.Spec.Volumes, volume)
				}
			}
		}
	}
	Expect(nonAdminClient.Create(testCtx, pod)).To(Succeed())
	ginkgo.DeferCleanup(func() error { return client.IgnoreNotFound(adminClient.Delete(testCtx, pod)) })
	phase := waitForVerifierPod(pod)
	Expect(pod.Status.ContainerStatuses).To(HaveLen(1))
	imageID := pod.Status.ContainerStatuses[0].ImageID
	Expect(imageID).To(ContainSubstring("sha256:"))
	logs, err := getContainerLogs(pod.Namespace, pod.Name, verifierContainer)
	Expect(err).NotTo(HaveOccurred())
	ginkgo.GinkgoWriter.Printf("Verifier image %s (runtime image ID %s), Job UID %s, upload Pod UID %s, artifact %q: %s\n",
		image, imageID, job.UID, attempt.UID, remote, strings.TrimSpace(logs))
	if expectStale {
		Expect(phase).To(Equal(corev1.PodFailed))
		Expect(strings.TrimSpace(logs)).To(Equal("archive verification failed: expected archive member metadata differs"))
		return
	}
	Expect(phase).To(Equal(corev1.PodSucceeded), logs)
	var result struct {
		Bytes  int64  `json:"bytes"`
		SHA256 string `json:"sha256"`
		Member string `json:"member"`
	}
	Expect(json.Unmarshal([]byte(logs), &result)).To(Succeed())
	Expect(result.Bytes).To(BeNumerically(">", 0))
	Expect(result.SHA256).To(MatchRegexp("^[a-f0-9]{64}$"))
	Expect(result.Member).To(Equal(member))
}

func verifierPod(namespace, name, image, container string, command ...string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: ptr.To(false),
			RestartPolicy:                corev1.RestartPolicyNever,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name: container, Image: image, Command: command,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
}

func fixtureCredentials(secret string) []corev1.EnvVar {
	env := make([]corev1.EnvVar, 0, 2)
	for _, item := range []struct{ name, key string }{{"SFTP_USERNAME", "username"}, {"SFTP_PASSWORD", "password"}} {
		env = append(env, corev1.EnvVar{
			Name: item.name,
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: item.key,
			}},
		})
	}
	return env
}

func waitForVerifierPod(pod *corev1.Pod) corev1.PodPhase {
	ginkgo.GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(nonAdminClient.Get(testCtx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
		g.Expect(pod.Status.Phase).To(BeElementOf(corev1.PodSucceeded, corev1.PodFailed))
	}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
	return pod.Status.Phase
}
