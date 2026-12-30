package mustgather

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	mustgatherv1 "github.com/openshift/must-gather-operator/api/v1"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const (
	// well-known dir for ca certificates to be mounted in a container,
	// canonical to `trustedCAMountPath`, de-coupled for test.
	wellKnownCADirForTest = "/etc/pki/tls/certs"
	// canonical to `outputVolumeName`, de-coupled for test.
	knownStorageVolumeMountNameForTest = "must-gather-output"
)

func Test_initializeJobTemplate(t *testing.T) {
	testName := "testName"
	testNamespace := "testNamespace"
	testServiceAccountRef := "testServiceAccountRef"
	pvcClaimName := "test-pvc"
	pvcSubPath := ptr.To("test-path")

	tests := []struct {
		name        string
		storage     *mustgatherv1.Storage
		caConfigMap string
	}{
		{
			name: "Without PVC",
		},
		{
			name: "With PVC",
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim: mustgatherv1.PersistentVolumeClaimReference{
						Name: pvcClaimName,
					},
					SubPath: pvcSubPath,
				},
			},
		},
		{
			name:        "With CA config map",
			caConfigMap: "trusted-ca-cert-001",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := initializeJobTemplate(testName, testNamespace, testServiceAccountRef, tt.storage, tt.caConfigMap, nil)
			if job.Spec.Template.Labels[networkPolicyLabel] != "default" || job.Spec.Template.Labels[jobNetworkPolicyLabel] != networkPolicyIdentity(testName) {
				t.Fatal("Pod network policy labels missing or inconsistent")
			}

			if got := job.Name; got != testName {
				t.Fatalf("job name from initializeJobTemplate() was not correctly set. got %v, wanted %v", got, testName)
			}

			if got := job.Namespace; got != testNamespace {
				t.Fatalf("job namespace from initializeJobTemplate() was not correctly set. got %v, wanted %v", got, testNamespace)
			}

			if got := job.Spec.Template.Spec.ServiceAccountName; got != testServiceAccountRef {
				t.Fatalf("job service account name from initializeJobTemplate() was not correctly set. got %v, wanted %v", got, testServiceAccountRef)
			}

			if (tt.storage != nil || tt.caConfigMap != "") && len(job.Spec.Template.Spec.Volumes) == 0 {
				t.Fatalf("expected at least one volume to be present")
			}

			foundStorageVolume := false
			foundCAVolume := false
			for _, v := range job.Spec.Template.Spec.Volumes {
				if v.Name == knownStorageVolumeMountNameForTest {
					foundStorageVolume = true

					if tt.storage != nil && v.PersistentVolumeClaim.ClaimName != tt.storage.PersistentVolume.Claim.Name {
						t.Fatalf("pvc claim name from initializeJobTemplate() was not correctly set. got %v, wanted %v", v.PersistentVolumeClaim.ClaimName, tt.storage.PersistentVolume.Claim.Name)
					}
				}

				if v.ConfigMap != nil && v.ConfigMap.Name == tt.caConfigMap {
					foundCAVolume = true

					if v.ConfigMap.Name != tt.caConfigMap {
						t.Fatalf("config map CA from initializeJobTemplate() was not correctly set. got %v, wanted %v", v.ConfigMap.Name, tt.caConfigMap)
					}
				}
			}

			if tt.storage != nil && !foundStorageVolume {
				t.Fatalf("expected volumeMount for storage was not found got %v", job.Spec.Template.Spec.Volumes)
			}

			if tt.caConfigMap != "" && !foundCAVolume {
				t.Fatalf("expected volumeMount for CA was not found got %v", job.Spec.Template.Spec.Volumes)
			}
		})
	}
}

func TestNetworkLabelsAcrossJobModes(t *testing.T) {
	for _, mode := range []string{"gather", "sftp", "obfuscate", "source"} {
		t.Run(mode, func(t *testing.T) {
			mg := mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", 70), Namespace: "ns"}}
			if mode == "sftp" {
				mg.Spec.UploadTarget = &mustgatherv1.UploadTargetSpec{Type: mustgatherv1.UploadTypeSFTP, SFTP: &mustgatherv1.SFTPSpec{CaseID: "123", CaseManagementAccountSecretRef: v1.LocalObjectReference{Name: "creds"}}}
			}
			if mode == "obfuscate" || mode == "source" {
				mg.Spec.Obfuscate = &mustgatherv1.ObfuscateConfig{Enabled: ptr.To(true)}
			}
			if mode == "source" {
				mg.Spec.Obfuscate.Source = &mustgatherv1.PersistentVolumeConfig{Claim: mustgatherv1.PersistentVolumeClaimReference{Name: "source"}}
			}
			job := getJobTemplate("custom-image", "upload", mg, "", "directory")
			if job.Spec.Template.Labels[networkPolicyLabel] != "default" || job.Spec.Template.Labels[jobNetworkPolicyLabel] != networkPolicyIdentity(mg.Name) || job.Spec.Template.Labels[appNameLabel] != appNameMustGather || job.Spec.Template.Labels[appManagedByLabel] != networkPolicyManager {
				t.Fatalf("missing network selection in %s mode", mode)
			}
			want := 2
			if mode == "gather" || mode == "source" {
				want = 1
			}
			if len(job.Spec.Template.Spec.Containers) != want {
				t.Fatalf("wrong container composition for %s", mode)
			}
		})
	}
}

func TestGatherObfuscatePVCWithSFTPIsolatesRawInput(t *testing.T) {
	for _, base := range []string{"", "   ", "/", "//", "  //  ", "collections", " /collections/nested/ "} {
		t.Run(fmt.Sprintf("base=%q", base), func(t *testing.T) {
			mg := mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "gather", Namespace: "ns"}, Spec: mustgatherv1.MustGatherSpec{
				Obfuscate:  &mustgatherv1.ObfuscateConfig{Enabled: ptr.To(true)},
				GatherSpec: &mustgatherv1.GatherSpec{Command: []string{"/custom"}},
				Storage: &mustgatherv1.Storage{Type: mustgatherv1.StorageTypePersistentVolume, PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim: mustgatherv1.PersistentVolumeClaimReference{Name: "pvc"}, SubPath: ptr.To(base),
				}},
				UploadTarget: &mustgatherv1.UploadTargetSpec{Type: mustgatherv1.UploadTypeSFTP, SFTP: &mustgatherv1.SFTPSpec{
					CaseID: "123", CaseManagementAccountSecretRef: v1.LocalObjectReference{Name: "creds"},
				}},
			}}
			job := getJobTemplate("image", "upload", mg, "", "invocation")
			runPath := "invocation"
			switch base {
			case "collections":
				runPath = "collections/invocation"
			case " /collections/nested/ ":
				runPath = "collections/nested/invocation"
			}
			gather := findGatherContainerInJob(t, job)
			upload := findUploadContainerInJob(t, job)
			if !strings.HasPrefix(gather.Command[2], gatherTrapPrefix+"\nchown 65534:65534 "+volumeUploadMountPath+" || true\n") {
				t.Fatalf("expected workspace ownership handoff after gather markers, got %q", gather.Command[2])
			}
			want := []v1.VolumeMount{
				{Name: outputVolumeName, MountPath: volumeMountPath, SubPath: runPath + "/raw"},
				{Name: outputVolumeName, MountPath: volumeUploadMountPath, SubPath: runPath},
			}
			for _, container := range []v1.Container{gather, upload} {
				if !reflect.DeepEqual(container.VolumeMounts, want) {
					t.Fatalf("%s mounts = %#v, want %#v", container.Name, container.VolumeMounts, want)
				}
			}
		})
	}
}

func TestGatherWithEmptyDirWorkspace(t *testing.T) {
	pvc := &mustgatherv1.Storage{
		Type: mustgatherv1.StorageTypePersistentVolume,
		PersistentVolume: mustgatherv1.PersistentVolumeConfig{
			Claim: mustgatherv1.PersistentVolumeClaimReference{Name: "pvc"},
		},
	}
	for _, tt := range []struct {
		name      string
		storage   *mustgatherv1.Storage
		obfuscate bool
		inputPath string
	}{
		{name: "disabled obfuscation with PVC", storage: pvc, inputPath: "invocation"},
		{name: "enabled obfuscation without PVC", obfuscate: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := &mustgatherv1.ObfuscateConfig{Enabled: ptr.To(tt.obfuscate)}
			gather := getGatherContainer("image", false, 0, tt.storage, "", nil, nil, nil, "invocation", config)
			upload := getUploadContainer("upload", tt.storage, "", "", "", false, nil, config, "invocation")
			input := v1.VolumeMount{Name: outputVolumeName, MountPath: volumeMountPath, SubPath: tt.inputPath}
			workspace := v1.VolumeMount{Name: uploadVolumeName, MountPath: volumeUploadMountPath}
			if !reflect.DeepEqual(gather.VolumeMounts, []v1.VolumeMount{input}) || strings.Contains(gather.Command[2], volumeUploadMountPath) {
				t.Fatalf("unexpected gather workspace access in %s", tt.name)
			}
			if !reflect.DeepEqual(upload.VolumeMounts, []v1.VolumeMount{input, workspace}) {
				t.Fatalf("unexpected upload mounts: %#v", upload.VolumeMounts)
			}
		})
	}
}

func Test_getGatherContainer(t *testing.T) {
	testSinceTime := time.Date(2026, 1, 7, 10, 0, 0, 0, time.UTC)
	testDirName := "must-gather.local.456789abcdef.20260617T143025Z.042315"

	tests := []struct {
		name            string
		audit           bool
		timeout         time.Duration
		mustGatherImage string
		storage         *mustgatherv1.Storage
		command         []string
		args            []string
		caConfigMap     string
		timeFilter      *GatherTimeFilter
		directoryName   string
	}{
		{
			name:            "no audit",
			timeout:         5 * time.Second,
			mustGatherImage: "quay.io/foo/bar/must-gather:latest",
		},
		{
			name:            "audit",
			audit:           true,
			timeout:         0 * time.Second,
			mustGatherImage: "quay.io/foo/bar/must-gather:latest",
		},
		{
			name:            "with trusted CA config map",
			timeout:         5 * time.Second,
			mustGatherImage: "quay.io/foo/bar/must-gather:latest",
			caConfigMap:     "trusted-ca-cert-001",
		},
		{
			name:    "with PVC and directory name",
			timeout: 5 * time.Second,
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim: mustgatherv1.PersistentVolumeClaimReference{
						Name: "test-pvc",
					},
					SubPath: ptr.To("test-path"),
				},
			},
			directoryName: testDirName,
		},
		{
			name:    "with PVC empty subPath uses directory name only",
			timeout: 5 * time.Second,
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "test-pvc"},
					SubPath: ptr.To(""),
				},
			},
			directoryName: testDirName,
		},
		{
			name:    "with PVC whitespace subPath uses directory name only",
			timeout: 5 * time.Second,
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "test-pvc"},
					SubPath: ptr.To("   "),
				},
			},
			directoryName: testDirName,
		},
		{
			name:    "with PVC slash-only subPath uses directory name only",
			timeout: 5 * time.Second,
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "test-pvc"},
					SubPath: ptr.To("/"),
				},
			},
			directoryName: testDirName,
		},
		{
			name:            "robust timeout",
			timeout:         1500 * time.Millisecond,
			mustGatherImage: "quay.io/foo/bar/must-gather:latest",
		},
		{
			name:            "custom command and args",
			timeout:         5 * time.Second,
			mustGatherImage: "quay.io/foo/bar/must-gather:latest",
			command:         []string{"/usr/bin/custom-gather"},
			args:            []string{"--verbose", "--subsystem=network"},
		},
		{
			name:            "with since duration",
			timeout:         5 * time.Second,
			mustGatherImage: "quay.io/foo/bar/must-gather:latest",
			timeFilter: &GatherTimeFilter{
				Since: 2 * time.Hour,
			},
		},
		{
			name:            "with sinceTime",
			timeout:         5 * time.Second,
			mustGatherImage: "quay.io/foo/bar/must-gather:latest",
			timeFilter: &GatherTimeFilter{
				SinceTime: &testSinceTime,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			container := getGatherContainer(tt.mustGatherImage, tt.audit, tt.timeout, tt.storage, tt.caConfigMap, tt.timeFilter, tt.command, tt.args, tt.directoryName, nil)

			if len(tt.command) == 0 {
				containerCommand := container.Command[2]
				if tt.audit && !strings.Contains(containerCommand, gatherCommandBinaryAudit) {
					t.Fatalf("gather container command expected with binary %v but it wasn't present", gatherCommandBinaryAudit)
				} else if !tt.audit && !strings.Contains(containerCommand, gatherCommandBinaryNoAudit) {
					t.Fatalf("gather container command expected with binary %v but it wasn't present", gatherCommandBinaryNoAudit)
				}
				timeoutInSeconds := int(math.Ceil(tt.timeout.Seconds()))
				if !strings.Contains(containerCommand, fmt.Sprintf("timeout %d", timeoutInSeconds)) {
					t.Fatalf("the duration was not present in the container command, got %v but wanted timeout %v", containerCommand, timeoutInSeconds)
				}
				if !strings.Contains(containerCommand, "set -o pipefail") {
					t.Fatalf("expected pipefail in gather command, got %v", containerCommand)
				}
				if !strings.Contains(containerCommand, gatherSuccessMarkerPath) {
					t.Fatalf("expected success marker path in gather command, got %v", containerCommand)
				}
				if !strings.Contains(containerCommand, gatherCompletionMarkerPath) {
					t.Fatalf("expected completion marker path in gather command, got %v", containerCommand)
				}
				if !strings.Contains(containerCommand, "trap") {
					t.Fatalf("expected EXIT trap in gather command, got %v", containerCommand)
				}
			} else {
				if container.Command[0] != "/bin/bash" || container.Command[1] != "-c" {
					t.Fatalf("expected custom command to be wrapped in bash, got %v", container.Command)
				}
				wrappedScript := container.Command[2]
				if !strings.Contains(wrappedScript, "\"$@\"") {
					t.Fatalf("expected wrapped script to contain \"$@\" passthrough, got %q", wrappedScript)
				}
				if !strings.Contains(wrappedScript, gatherSuccessMarkerPath) {
					t.Fatalf("expected success marker in wrapped custom command, got %q", wrappedScript)
				}
				if !strings.Contains(wrappedScript, gatherCompletionMarkerPath) {
					t.Fatalf("expected completion marker in wrapped custom command, got %q", wrappedScript)
				}
				expectedArgs := make([]string, 0, len(tt.command)+len(tt.args))
				expectedArgs = append(expectedArgs, tt.command...)
				expectedArgs = append(expectedArgs, tt.args...)
				if !reflect.DeepEqual(container.Args, expectedArgs) {
					t.Fatalf("expected container args %v but got %v", expectedArgs, container.Args)
				}
			}

			if container.Image != tt.mustGatherImage {
				t.Fatalf("expected container image %v but got %v", tt.mustGatherImage, container.Image)
			}

			// Check trusted CA configmap volume mount behavior
			foundTrustedCAMount := false
			for _, vm := range container.VolumeMounts {
				if vm.Name == trustedCAVolumeName {
					foundTrustedCAMount = true
					if vm.MountPath != wellKnownCADirForTest {
						t.Fatalf("trusted CA volume mount path was not correctly set. got %v, wanted %v", vm.MountPath, wellKnownCADirForTest)
					}
					if !vm.ReadOnly {
						t.Fatalf("trusted CA volume mount expected to be read-only")
					}
				}
			}
			if tt.caConfigMap != "" && !foundTrustedCAMount {
				t.Fatalf("expected trusted CA volume mount to be present when caConfigMap is provided")
			}
			if tt.caConfigMap == "" && foundTrustedCAMount {
				t.Fatalf("did not expect trusted CA volume mount when caConfigMap is empty")
			}

			if tt.storage != nil {
				if len(container.VolumeMounts) == 0 {
					t.Fatalf("expected at least one volume mount when storage is provided")
				}
				volumeMount := container.VolumeMounts[0]
				if volumeMount.Name != outputVolumeName {
					t.Fatalf("volume mount name was not correctly set. got %v, wanted %v", volumeMount.Name, outputVolumeName)
				}
				base := strings.Trim(strings.TrimSpace(derefString(tt.storage.PersistentVolume.SubPath)), "/")
				wantSubPath := path.Join(base, tt.directoryName)
				if volumeMount.SubPath != wantSubPath {
					t.Fatalf("volume mount subPath was not correctly set. got %q, wanted %q", volumeMount.SubPath, wantSubPath)
				}
			}

			// Check time filter environment variables
			if tt.timeFilter != nil {
				envMap := envValues(container)
				if tt.timeFilter.Since > 0 {
					if envMap[gatherEnvSince] != tt.timeFilter.Since.String() {
						t.Fatalf("expected %s env var to be %v, got %v", gatherEnvSince, tt.timeFilter.Since.String(), envMap[gatherEnvSince])
					}
				}
				if tt.timeFilter.SinceTime != nil {
					expectedTime := tt.timeFilter.SinceTime.Format(time.RFC3339)
					if envMap[gatherEnvSinceTime] != expectedTime {
						t.Fatalf("expected %s env var to be %v, got %v", gatherEnvSinceTime, expectedTime, envMap[gatherEnvSinceTime])
					}
				}
			}
		})
	}
}

func Test_getUploadContainer(t *testing.T) {
	testDirName := "must-gather.local.456789abcdef.20260617T143025Z.042315"

	tests := []struct {
		name             string
		operatorImage    string
		caseID           string
		host             *string
		internalUser     *bool
		storage          *mustgatherv1.Storage
		httpProxy        string
		httpsProxy       string
		noProxy          string
		mountCAConfigMap bool
		secretKeyRefName v1.LocalObjectReference
		directoryName    string
	}{
		{
			name:             "All fields present",
			operatorImage:    "testImage",
			caseID:           "1234",
			host:             ptr.To("sftp.example.com"),
			internalUser:     ptr.To(true),
			httpProxy:        "testHttpProxy",
			httpsProxy:       "testHttpsProxy",
			noProxy:          "testNoProxy",
			secretKeyRefName: v1.LocalObjectReference{Name: "testSecretKeyRefName"},
		},
		{
			name:             "Non-internal user",
			operatorImage:    "testImage",
			caseID:           "1234",
			httpProxy:        "testHttpProxy",
			httpsProxy:       "testHttpsProxy",
			noProxy:          "testNoProxy",
			secretKeyRefName: v1.LocalObjectReference{Name: "testSecretKeyRefName"},
		},
		{
			name:             "No http proxy envar",
			operatorImage:    "testImage",
			caseID:           "1234",
			httpsProxy:       "testHttpsProxy",
			noProxy:          "testNoProxy",
			secretKeyRefName: v1.LocalObjectReference{Name: "testSecretKeyRefName"},
		},
		{
			name:             "No https proxy envar",
			operatorImage:    "testImage",
			caseID:           "1234",
			httpProxy:        "testHttpProxy",
			noProxy:          "testNoProxy",
			secretKeyRefName: v1.LocalObjectReference{Name: "testSecretKeyRefName"},
		},
		{
			name:             "No noproxy envar",
			operatorImage:    "testImage",
			caseID:           "1234",
			httpProxy:        "testHttpProxy",
			httpsProxy:       "testHttpsProxy",
			secretKeyRefName: v1.LocalObjectReference{Name: "testSecretKeyRefName"},
		},
		{
			name:             "With trusted CA config map",
			operatorImage:    "testImage",
			caseID:           "1234",
			httpProxy:        "testHttpProxy",
			httpsProxy:       "testHttpsProxy",
			secretKeyRefName: v1.LocalObjectReference{Name: "testSecretKeyRefName"},
			mountCAConfigMap: true,
		},
		{
			name:          "With PVC subPath and directory name",
			operatorImage: "testImage",
			caseID:        "1234",
			secretKeyRefName: v1.LocalObjectReference{
				Name: "testSecretKeyRefName",
			},
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim: mustgatherv1.PersistentVolumeClaimReference{
						Name: "test-pvc",
					},
					SubPath: ptr.To("test-path"),
				},
			},
			directoryName: testDirName,
		},
		{
			name:          "With PVC empty subPath uses directory name only",
			operatorImage: "testImage",
			caseID:        "1234",
			secretKeyRefName: v1.LocalObjectReference{
				Name: "testSecretKeyRefName",
			},
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "test-pvc"},
					SubPath: ptr.To(""),
				},
			},
			directoryName: testDirName,
		},
		{
			name:          "With PVC whitespace subPath uses directory name only",
			operatorImage: "testImage",
			caseID:        "1234",
			secretKeyRefName: v1.LocalObjectReference{
				Name: "testSecretKeyRefName",
			},
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "test-pvc"},
					SubPath: ptr.To("   "),
				},
			},
			directoryName: testDirName,
		},
		{
			name:          "With PVC slash-only subPath uses directory name only",
			operatorImage: "testImage",
			caseID:        "1234",
			secretKeyRefName: v1.LocalObjectReference{
				Name: "testSecretKeyRefName",
			},
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "test-pvc"},
					SubPath: ptr.To("/"),
				},
			},
			directoryName: testDirName,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testFailed := false
			sftp := &mustgatherv1.SFTPSpec{
				CaseID:                         tt.caseID,
				Host:                           tt.host,
				InternalUser:                   tt.internalUser,
				CaseManagementAccountSecretRef: tt.secretKeyRefName,
			}
			container := getUploadContainer(tt.operatorImage, tt.storage, tt.httpProxy, tt.httpsProxy, tt.noProxy, tt.mountCAConfigMap, sftp, nil, tt.directoryName)

			if container.Image != tt.operatorImage {
				t.Fatalf("expected container image %v but got %v", tt.operatorImage, container.Image)
			}

			if tt.mountCAConfigMap {
				mountedCAExists := false
				for _, vm := range container.VolumeMounts {
					if vm.MountPath == wellKnownCADirForTest {
						mountedCAExists = true
					}
				}

				if !mountedCAExists {
					t.Fatalf("expected a CA cert volumeMount in upload container")
				}
			}

			if tt.storage != nil && tt.storage.Type == mustgatherv1.StorageTypePersistentVolume {
				var outputMount *v1.VolumeMount
				for i := range container.VolumeMounts {
					if container.VolumeMounts[i].Name == outputVolumeName {
						outputMount = &container.VolumeMounts[i]
						break
					}
				}
				if outputMount == nil {
					t.Fatalf("expected output volume mount %q to be present", outputVolumeName)
				}
				base := strings.Trim(strings.TrimSpace(derefString(tt.storage.PersistentVolume.SubPath)), "/")
				wantSubPath := path.Join(base, tt.directoryName)
				if outputMount.SubPath != wantSubPath {
					t.Fatalf("expected output volume mount subPath %q but got %q", wantSubPath, outputMount.SubPath)
				}
			}

			for _, env := range container.Env {
				switch env.Name {
				case uploadEnvCaseID:
					if env.Value != tt.caseID {
						t.Fatalf("expected case ID envar %v but got %v", tt.caseID, env.Value)
					}
				case uploadEnvHost:
					wantHost := effectiveSFTPHost(&mustgatherv1.SFTPSpec{Host: tt.host})
					if env.Value != wantHost {
						t.Fatalf("expected host envar %v but got %v", wantHost, env.Value)
					}
				case uploadEnvInternalUser:
					if env.Value != strconv.FormatBool(ptr.Deref(tt.internalUser, false)) {
						t.Fatalf("expected internal user envar %v but got %v", ptr.Deref(tt.internalUser, false), env.Value)
					}
				case uploadEnvHTTPProxy:
					if env.Value != tt.httpProxy {
						t.Fatalf("expected httpproxy envar %v but got %v", tt.httpProxy, env.Value)
					}
				case uploadEnvHTTPSProxy:
					if env.Value != tt.httpsProxy {
						t.Fatalf("expected httpsproxy envar %v but got %v", tt.httpsProxy, env.Value)
					}
				case uploadEnvNoProxy:
					if env.Value != tt.noProxy {
						t.Fatalf("expected noproxy envar %v but got %v", tt.noProxy, env.Value)
					}
				case uploadEnvUsername, uploadEnvPassword:
					if !reflect.DeepEqual(env.ValueFrom.SecretKeyRef.LocalObjectReference, tt.secretKeyRefName) {
						t.Fatalf("expected %v envar to have secret key ref name %v but got %v", env.Name, tt.secretKeyRefName.Name, env.ValueFrom.SecretKeyRef.Name)
					}
				}

				if testFailed {
					t.Error()
				}
			}
		})
	}
}

func Test_getJobTemplate_GatherSpec_BuildsTimeFilter(t *testing.T) {
	t.Setenv(DefaultMustGatherImageEnv, "quay.io/foo/bar/must-gather:latest")

	sinceTime := metav1.NewTime(time.Date(2026, 1, 7, 10, 11, 12, 0, time.UTC))

	tests := []struct {
		name        string
		gatherSpec  *mustgatherv1.GatherSpec
		wantSince   string
		wantSinceTs string
	}{
		{
			name: "no gatherSpec means no time filter env vars",
		},
		{
			name:       "gatherSpec with since builds timeFilter.Since",
			gatherSpec: &mustgatherv1.GatherSpec{Since: &metav1.Duration{Duration: 2 * time.Hour}},
			wantSince:  "2h0m0s",
		},
		{
			name:        "gatherSpec with sinceTime builds timeFilter.SinceTime",
			gatherSpec:  &mustgatherv1.GatherSpec{SinceTime: &sinceTime},
			wantSinceTs: "2026-01-07T10:11:12Z",
		},
		{
			name:       "gatherSpec present but with no since/sinceTime means no time filter env vars",
			gatherSpec: &mustgatherv1.GatherSpec{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mg := mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: "ns"},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					GatherSpec:         tt.gatherSpec,
				},
			}

			job := getJobTemplate("img", "operator-image", mg, "", "must-gather.local.test.20240101T120000Z.000001")
			gather := findGatherContainerInJob(t, job)
			got := envValues(gather)

			if tt.wantSince == "" {
				if _, ok := got[gatherEnvSince]; ok {
					t.Fatalf("did not expect %s env var, got %v", gatherEnvSince, got[gatherEnvSince])
				}
			} else if got[gatherEnvSince] != tt.wantSince {
				t.Fatalf("expected %s=%s, got %s", gatherEnvSince, tt.wantSince, got[gatherEnvSince])
			}

			if tt.wantSinceTs == "" {
				if _, ok := got[gatherEnvSinceTime]; ok {
					t.Fatalf("did not expect %s env var, got %v", gatherEnvSinceTime, got[gatherEnvSinceTime])
				}
			} else if got[gatherEnvSinceTime] != tt.wantSinceTs {
				t.Fatalf("expected %s=%s, got %s", gatherEnvSinceTime, tt.wantSinceTs, got[gatherEnvSinceTime])
			}
		})
	}
}

func Test_getJobTemplate_ProxyAuditTimeout(t *testing.T) {
	t.Setenv(DefaultMustGatherImageEnv, "quay.io/foo/bar/must-gather:latest")

	timeout := metav1.Duration{Duration: 5 * time.Second}

	tests := []struct {
		name        string
		audit       *bool
		timeout     *metav1.Duration
		httpProxy   string
		httpsProxy  string
		noProxy     string
		wantAudit   bool
		wantTimeout string
		wantProxies bool
	}{
		{
			name:        "audit false and nil timeout default; no proxy env vars",
			wantAudit:   false,
			wantTimeout: "timeout 0",
			wantProxies: false,
		},
		{
			name:        "audit true and timeout set; proxy env vars propagate to upload container",
			audit:       ptr.To(true),
			timeout:     &timeout,
			httpProxy:   "http://proxy.example:8080",
			httpsProxy:  "https://proxy.example:8443",
			noProxy:     "127.0.0.1,localhost,.cluster.local",
			wantAudit:   true,
			wantTimeout: "timeout 5",
			wantProxies: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Always set proxy vars per test case to avoid leakage from host env.
			t.Setenv("HTTP_PROXY", tt.httpProxy)
			t.Setenv("HTTPS_PROXY", tt.httpsProxy)
			t.Setenv("NO_PROXY", tt.noProxy)

			mg := mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: "ns"},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					MustGatherTimeout:  tt.timeout,
					GatherSpec: &mustgatherv1.GatherSpec{
						Audit: tt.audit,
					},
					UploadTarget: &mustgatherv1.UploadTargetSpec{
						Type: mustgatherv1.UploadTypeSFTP,
						SFTP: &mustgatherv1.SFTPSpec{
							CaseID: "1234",
							Host:   ptr.To("sftp.example.com"),
							CaseManagementAccountSecretRef: v1.LocalObjectReference{
								Name: "case-mgmt-secret",
							},
						},
					},
				},
			}

			job := getJobTemplate("image", "operator-image", mg, "", "must-gather.local.test.20240101T120000Z.000001")

			gather := findGatherContainerInJob(t, job)
			gatherCmd := gather.Command[2]
			if tt.wantAudit {
				if !strings.Contains(gatherCmd, gatherCommandBinaryAudit) {
					t.Fatalf("expected gather command to contain %v but got %v", gatherCommandBinaryAudit, gatherCmd)
				}
			} else {
				if !strings.Contains(gatherCmd, gatherCommandBinaryNoAudit) {
					t.Fatalf("expected gather command to contain %v but got %v", gatherCommandBinaryNoAudit, gatherCmd)
				}
			}
			if !strings.Contains(gatherCmd, tt.wantTimeout) {
				t.Fatalf("expected gather command to contain %q but got %q", tt.wantTimeout, gatherCmd)
			}

			upload := findUploadContainerInJob(t, job)
			uploadEnv := envValues(upload)
			if tt.wantProxies {
				if uploadEnv[uploadEnvHTTPProxy] != tt.httpProxy {
					t.Fatalf("expected %s=%v, got %v", uploadEnvHTTPProxy, tt.httpProxy, uploadEnv[uploadEnvHTTPProxy])
				}
				if uploadEnv[uploadEnvHTTPSProxy] != tt.httpsProxy {
					t.Fatalf("expected %s=%v, got %v", uploadEnvHTTPSProxy, tt.httpsProxy, uploadEnv[uploadEnvHTTPSProxy])
				}
				if uploadEnv[uploadEnvNoProxy] != tt.noProxy {
					t.Fatalf("expected %s=%v, got %v", uploadEnvNoProxy, tt.noProxy, uploadEnv[uploadEnvNoProxy])
				}
			} else {
				if _, ok := uploadEnv[uploadEnvHTTPProxy]; ok {
					t.Fatalf("did not expect %s env var, got %v", uploadEnvHTTPProxy, uploadEnv[uploadEnvHTTPProxy])
				}
				if _, ok := uploadEnv[uploadEnvHTTPSProxy]; ok {
					t.Fatalf("did not expect %s env var, got %v", uploadEnvHTTPSProxy, uploadEnv[uploadEnvHTTPSProxy])
				}
				if _, ok := uploadEnv[uploadEnvNoProxy]; ok {
					t.Fatalf("did not expect %s env var, got %v", uploadEnvNoProxy, uploadEnv[uploadEnvNoProxy])
				}
			}
		})
	}
}

func Test_getJobTemplate_FilenamePrefix(t *testing.T) {
	t.Setenv(DefaultMustGatherImageEnv, "quay.io/foo/bar/must-gather:latest")

	directoryName := "must-gather.local.456789abcdef.20260617T143025Z.042315"

	mg := mustgatherv1.MustGather{
		ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: "ns"},
		Spec: mustgatherv1.MustGatherSpec{
			ServiceAccountName: "default",
			UploadTarget: &mustgatherv1.UploadTargetSpec{
				Type: mustgatherv1.UploadTypeSFTP,
				SFTP: &mustgatherv1.SFTPSpec{
					CaseID: "1234",
					Host:   ptr.To("sftp.example.com"),
					CaseManagementAccountSecretRef: v1.LocalObjectReference{
						Name: "case-mgmt-secret",
					},
				},
			},
		},
	}

	job := getJobTemplate("img", "operator-image", mg, "", directoryName)
	upload := findUploadContainerInJob(t, job)
	uploadEnv := envValues(upload)

	val, ok := uploadEnv[uploadEnvFilenamePrefix]
	if !ok {
		t.Fatalf("expected %s env var in upload container, not found", uploadEnvFilenamePrefix)
	}
	if val != directoryName {
		t.Fatalf("expected %s=%s, got %s", uploadEnvFilenamePrefix, directoryName, val)
	}
}

func Test_getJobTemplate_GatherObfuscatePVC(t *testing.T) {
	t.Setenv(DefaultMustGatherImageEnv, "quay.io/foo/bar/must-gather:latest")

	directoryName := "must-gather.local.abc123.20260722T120000Z.042315"

	tests := []struct {
		name    string
		storage *mustgatherv1.Storage
		subPath string
	}{
		{
			name: "Gather + Obfuscate + PVC with subPath",
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "mg-pvc"},
					SubPath: ptr.To("collections"),
				},
			},
			subPath: "collections",
		},
		{
			name: "Gather + Obfuscate + PVC without subPath",
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim: mustgatherv1.PersistentVolumeClaimReference{Name: "mg-pvc"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mg := mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: "ns"},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					Storage:            tt.storage,
					Obfuscate: &mustgatherv1.ObfuscateConfig{
						Enabled: ToPtr(true),
					},
				},
			}

			job := getJobTemplate("img", "operator-image", mg, "", directoryName)

			// Gather container must be present (no obfuscate.source)
			gather := findGatherContainerInJob(t, job)
			gatherCmd := gather.Command[2]
			if !strings.Contains(gatherCmd, "chown 65534:65534 "+volumeUploadMountPath) {
				t.Fatalf("expected gather command to hand off the PVC workspace, got %q", gatherCmd)
			}
			if !strings.Contains(gatherCmd, obfuscateChownSuffix) {
				t.Fatalf("expected gather command to contain chown suffix for obfuscation, got %q", gatherCmd)
			}

			// Upload container must be present (obfuscate.enabled)
			upload := findUploadContainerInJob(t, job)
			uploadEnv := envValues(upload)

			if uploadEnv[obfuscateEnvEnabled] != "true" {
				t.Fatalf("expected %s=true, got %q", obfuscateEnvEnabled, uploadEnv[obfuscateEnvEnabled])
			}

			// Upload volume should stay emptyDir (PVC is mounted via the output volume)
			var uploadVol *v1.Volume
			for i := range job.Spec.Template.Spec.Volumes {
				if job.Spec.Template.Spec.Volumes[i].Name == uploadVolumeName {
					uploadVol = &job.Spec.Template.Spec.Volumes[i]
					break
				}
			}
			if uploadVol == nil {
				t.Fatalf("expected upload volume %q", uploadVolumeName)
			}
			if uploadVol.EmptyDir == nil {
				t.Fatalf("expected upload volume to be emptyDir (PVC reuse is via mount, not volume)")
			}

			// Upload mount should reference the output volume (PVC-backed) with correct SubPath
			var uploadMount *v1.VolumeMount
			for i := range upload.VolumeMounts {
				if upload.VolumeMounts[i].MountPath == volumeUploadMountPath {
					uploadMount = &upload.VolumeMounts[i]
					break
				}
			}
			if uploadMount == nil {
				t.Fatalf("expected upload mount at %q", volumeUploadMountPath)
			}
			if uploadMount.Name != outputVolumeName {
				t.Fatalf("expected upload mount to reference %q (PVC-backed), got %q", outputVolumeName, uploadMount.Name)
			}
			base := strings.Trim(strings.TrimSpace(tt.subPath), "/")
			wantSubPath := path.Join(base, directoryName)
			for _, container := range []v1.Container{gather, upload} {
				input := container.VolumeMounts[0]
				if input.Name != outputVolumeName || input.MountPath != volumeMountPath || input.SubPath != wantSubPath+"/raw" {
					t.Fatalf("%s must mount only raw input at %s, got %#v", container.Name, volumeMountPath, input)
				}
			}
			if uploadMount.SubPath != wantSubPath {
				t.Fatalf("expected upload mount SubPath %q, got %q", wantSubPath, uploadMount.SubPath)
			}

			// No SFTP env vars should be set (no uploadTarget)
			if _, ok := uploadEnv[uploadEnvUsername]; ok {
				t.Fatalf("expected no %s env var in Gather+Obfuscate+PVC mode", uploadEnvUsername)
			}
			if _, ok := uploadEnv[uploadEnvCaseID]; ok {
				t.Fatalf("expected no %s env var in Gather+Obfuscate+PVC mode", uploadEnvCaseID)
			}
		})
	}
}

func Test_getJobTemplate_ObfuscateSourceSkipsGather(t *testing.T) {
	t.Setenv(DefaultMustGatherImageEnv, "quay.io/foo/bar/must-gather:latest")

	mg := mustgatherv1.MustGather{
		ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: "ns"},
		Spec: mustgatherv1.MustGatherSpec{
			ServiceAccountName: "default",
			Obfuscate: &mustgatherv1.ObfuscateConfig{
				Enabled: ToPtr(true),
				Source: &mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "existing-pvc"},
					SubPath: ptr.To("bundles/run-1"),
				},
			},
		},
	}

	job := getJobTemplate("img", "operator-image", mg, "", "dir-name")

	// No gather container when source is provided
	for _, c := range job.Spec.Template.Spec.Containers {
		if c.Name == gatherContainerName {
			t.Fatalf("expected no gather container when obfuscate.source is set")
		}
	}

	// Upload container must be present
	upload := findUploadContainerInJob(t, job)

	// Output volume should be the source PVC (read-only)
	var outputVol *v1.Volume
	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == outputVolumeName {
			outputVol = &job.Spec.Template.Spec.Volumes[i]
			break
		}
	}
	if outputVol == nil || outputVol.PersistentVolumeClaim == nil {
		t.Fatalf("expected output volume to be backed by source PVC")
	}
	if outputVol.PersistentVolumeClaim.ClaimName != "existing-pvc" {
		t.Fatalf("expected output volume PVC claim %q, got %q", "existing-pvc", outputVol.PersistentVolumeClaim.ClaimName)
	}
	if !outputVol.PersistentVolumeClaim.ReadOnly {
		t.Fatalf("expected source PVC to be mounted read-only")
	}

	// Output mount should have SubPath and be read-only
	var outputMount *v1.VolumeMount
	for i := range upload.VolumeMounts {
		if upload.VolumeMounts[i].Name == outputVolumeName && upload.VolumeMounts[i].MountPath == volumeMountPath {
			outputMount = &upload.VolumeMounts[i]
			break
		}
	}
	if outputMount == nil {
		t.Fatalf("expected output volume mount")
	}
	if !outputMount.ReadOnly {
		t.Fatalf("expected output mount to be read-only")
	}
	if outputMount.SubPath != "bundles/run-1" {
		t.Fatalf("expected output mount SubPath %q, got %q", "bundles/run-1", outputMount.SubPath)
	}

	// Upload mount should stay on emptyDir (uploadVolumeName), NOT redirected to source PVC
	var uploadMount *v1.VolumeMount
	for i := range upload.VolumeMounts {
		if upload.VolumeMounts[i].MountPath == volumeUploadMountPath {
			uploadMount = &upload.VolumeMounts[i]
			break
		}
	}
	if uploadMount == nil {
		t.Fatalf("expected upload mount at %q", volumeUploadMountPath)
	}
	if uploadMount.Name != uploadVolumeName {
		t.Fatalf("expected upload mount to reference %q (emptyDir), got %q", uploadVolumeName, uploadMount.Name)
	}

	// Upload volume should be emptyDir
	var uploadVol *v1.Volume
	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == uploadVolumeName {
			uploadVol = &job.Spec.Template.Spec.Volumes[i]
			break
		}
	}
	if uploadVol == nil || uploadVol.EmptyDir == nil {
		t.Fatalf("upload volume should be emptyDir in source mode")
	}

	// Upload command should be direct (no gather polling)
	uploadCmd := upload.Command[2]
	if !strings.Contains(uploadCmd, uploadCommandDirect) {
		t.Fatalf("expected direct upload command for source mode, got %q", uploadCmd)
	}

	// No init containers needed (source PVC is read-only, upload goes to emptyDir)
	if len(job.Spec.Template.Spec.InitContainers) != 0 {
		t.Fatalf("source mode should not have init containers, got %d", len(job.Spec.Template.Spec.InitContainers))
	}
}

func Test_obfuscateHelpers(t *testing.T) {
	t.Run("isObfuscateEnabled", func(t *testing.T) {
		if isObfuscateEnabled(nil) {
			t.Fatal("expected false for nil")
		}
		if isObfuscateEnabled(&mustgatherv1.ObfuscateConfig{}) {
			t.Fatal("expected false when Enabled is nil")
		}
		if isObfuscateEnabled(&mustgatherv1.ObfuscateConfig{Enabled: ToPtr(false)}) {
			t.Fatal("expected false when Enabled is false")
		}
		if !isObfuscateEnabled(&mustgatherv1.ObfuscateConfig{Enabled: ToPtr(true)}) {
			t.Fatal("expected true when Enabled is true")
		}
	})

	t.Run("shouldAppendObfuscateChown", func(t *testing.T) {
		if shouldAppendObfuscateChown(nil) {
			t.Fatal("expected false for nil")
		}
		if shouldAppendObfuscateChown(&mustgatherv1.ObfuscateConfig{Enabled: ToPtr(true), Source: &mustgatherv1.PersistentVolumeConfig{Claim: mustgatherv1.PersistentVolumeClaimReference{Name: "pvc"}}}) {
			t.Fatal("expected false when source is set (no gather container)")
		}
		if !shouldAppendObfuscateChown(&mustgatherv1.ObfuscateConfig{Enabled: ToPtr(true)}) {
			t.Fatal("expected true when enabled and no source")
		}
	})

	t.Run("shouldAddUploadContainer", func(t *testing.T) {
		mg := mustgatherv1.MustGather{
			Spec: mustgatherv1.MustGatherSpec{
				Obfuscate: &mustgatherv1.ObfuscateConfig{Enabled: ToPtr(true)},
			},
		}
		if !shouldAddUploadContainer(mg) {
			t.Fatal("expected true when obfuscate enabled")
		}

		mgNoObfuscate := mustgatherv1.MustGather{
			Spec: mustgatherv1.MustGatherSpec{},
		}
		if shouldAddUploadContainer(mgNoObfuscate) {
			t.Fatal("expected false when no obfuscate and no upload target")
		}
	})

	t.Run("getObfuscateConfigMapRefName", func(t *testing.T) {
		if getObfuscateConfigMapRefName(nil) != "" {
			t.Fatal("expected empty for nil")
		}
		ref := &mustgatherv1.ObfuscateConfig{
			ObfuscationConfigRef: &v1.LocalObjectReference{Name: "my-config"},
		}
		if getObfuscateConfigMapRefName(ref) != "my-config" {
			t.Fatal("expected my-config")
		}
	})

	t.Run("hasObfuscateSource", func(t *testing.T) {
		if hasObfuscateSource(nil) {
			t.Fatal("expected false for nil")
		}
		src := &mustgatherv1.ObfuscateConfig{
			Source: &mustgatherv1.PersistentVolumeConfig{
				Claim: mustgatherv1.PersistentVolumeClaimReference{Name: "pvc"},
			},
		}
		if !hasObfuscateSource(src) {
			t.Fatal("expected true with valid source claim")
		}
	})
}

func Test_getGatherContainer_ChownSuffix(t *testing.T) {
	container := getGatherContainer("img", false, 5*time.Second, nil, "", nil, nil, nil, "", &mustgatherv1.ObfuscateConfig{Enabled: ToPtr(true)})
	gatherCmd := container.Command[2]
	if !strings.Contains(gatherCmd, obfuscateChownSuffix) {
		t.Fatalf("expected chown suffix when obfuscate enabled, got %q", gatherCmd)
	}
	if !strings.Contains(gatherCmd, gatherSuccessMarkerPath) {
		t.Fatal("obfuscate chown suffix must write success marker")
	}

	containerNoObfuscate := getGatherContainer("img", false, 5*time.Second, nil, "", nil, nil, nil, "", nil)
	gatherCmdNoObfuscate := containerNoObfuscate.Command[2]
	if strings.Contains(gatherCmdNoObfuscate, obfuscateChownSuffix) {
		t.Fatalf("expected no chown suffix without obfuscation, got %q", gatherCmdNoObfuscate)
	}

	containerCustomCmd := getGatherContainer("img", false, 5*time.Second, nil, "", nil, []string{"/custom"}, []string{"--flag"}, "", &mustgatherv1.ObfuscateConfig{Enabled: ToPtr(true)})
	if len(containerCustomCmd.Command) != 4 || containerCustomCmd.Command[0] != "/bin/bash" {
		t.Fatalf("expected custom command to be wrapped in bash for chown, got %v", containerCustomCmd.Command)
	}
	wrappedScript := containerCustomCmd.Command[2]
	if !strings.Contains(wrappedScript, `"$@"`) {
		t.Fatalf("expected wrapped script to contain \"$@\" passthrough, got %q", wrappedScript)
	}
	if !strings.Contains(wrappedScript, obfuscateChownSuffix) {
		t.Fatalf("expected wrapped script to contain chown suffix, got %q", wrappedScript)
	}
	expectedArgs := []string{"/custom", "--flag"}
	if len(containerCustomCmd.Args) != len(expectedArgs) {
		t.Fatalf("expected %d args, got %d: %v", len(expectedArgs), len(containerCustomCmd.Args), containerCustomCmd.Args)
	}
	for i, want := range expectedArgs {
		if containerCustomCmd.Args[i] != want {
			t.Fatalf("args[%d]: expected %q, got %q", i, want, containerCustomCmd.Args[i])
		}
	}

	containerCustomCmdNoObfuscate := getGatherContainer("img", false, 5*time.Second, nil, "", nil, []string{"/custom"}, nil, "", nil)
	if len(containerCustomCmdNoObfuscate.Command) != 4 || containerCustomCmdNoObfuscate.Command[0] != "/bin/bash" {
		t.Fatalf("expected custom command without obfuscate to be wrapped in bash for success marker, got %v", containerCustomCmdNoObfuscate.Command)
	}
	wrappedScriptNoObfuscate := containerCustomCmdNoObfuscate.Command[2]
	if !strings.Contains(wrappedScriptNoObfuscate, `"$@"`) {
		t.Fatalf("expected wrapped script to contain \"$@\" passthrough, got %q", wrappedScriptNoObfuscate)
	}
	if !strings.Contains(wrappedScriptNoObfuscate, gatherSuccessMarkerPath) {
		t.Fatalf("expected success marker in wrapped custom command, got %q", wrappedScriptNoObfuscate)
	}
	if strings.Contains(wrappedScriptNoObfuscate, "chown") {
		t.Fatalf("expected no chown suffix without obfuscate, got %q", wrappedScriptNoObfuscate)
	}
}

func Test_getUploadContainer_ObfuscateConfigMount(t *testing.T) {
	obfuscate := &mustgatherv1.ObfuscateConfig{
		Enabled:              ToPtr(true),
		ObfuscationConfigRef: &v1.LocalObjectReference{Name: "custom-rules"},
	}
	container := getUploadContainer("img", nil, "", "", "", false, nil, obfuscate, "dir")

	env := envValues(container)
	if env[obfuscateEnvEnabled] != "true" {
		t.Fatalf("expected %s=true", obfuscateEnvEnabled)
	}
	if env[obfuscateEnvConfig] != obfuscateConfigMountPath {
		t.Fatalf("expected %s=%s, got %s", obfuscateEnvConfig, obfuscateConfigMountPath, env[obfuscateEnvConfig])
	}

	foundConfigMount := false
	for _, vm := range container.VolumeMounts {
		if vm.Name == obfuscateConfigVolumeName {
			foundConfigMount = true
			if vm.SubPath != obfuscateConfigMapKey {
				t.Fatalf("expected config mount SubPath %q, got %q", obfuscateConfigMapKey, vm.SubPath)
			}
			if !vm.ReadOnly {
				t.Fatalf("expected config mount to be read-only")
			}
		}
	}
	if !foundConfigMount {
		t.Fatalf("expected obfuscate config volume mount")
	}
}

func Test_outputSubPath(t *testing.T) {
	tests := []struct {
		name          string
		storage       *mustgatherv1.Storage
		directoryName string
		wantPath      string
		wantOk        bool
	}{
		{
			name:     "nil storage returns empty",
			storage:  nil,
			wantPath: "",
			wantOk:   false,
		},
		{
			name: "PVC with subPath and directoryName",
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "pvc"},
					SubPath: ptr.To("base-path"),
				},
			},
			directoryName: "must-gather.local.abc.20260101T000000Z.123456",
			wantPath:      "base-path/must-gather.local.abc.20260101T000000Z.123456",
			wantOk:        true,
		},
		{
			name: "PVC with empty subPath and directoryName",
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "pvc"},
					SubPath: ptr.To(""),
				},
			},
			directoryName: "must-gather.local.abc.20260101T000000Z.123456",
			wantPath:      "must-gather.local.abc.20260101T000000Z.123456",
			wantOk:        true,
		},
		{
			name: "PVC with whitespace subPath and directoryName",
			storage: &mustgatherv1.Storage{
				Type: mustgatherv1.StorageTypePersistentVolume,
				PersistentVolume: mustgatherv1.PersistentVolumeConfig{
					Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "pvc"},
					SubPath: ptr.To("  / "),
				},
			},
			directoryName: "must-gather.local.abc.20260101T000000Z.123456",
			wantPath:      "must-gather.local.abc.20260101T000000Z.123456",
			wantOk:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotPath, gotOk := outputSubPath(tt.storage, tt.directoryName)
			if gotOk != tt.wantOk {
				t.Fatalf("outputSubPath() ok = %v, want %v", gotOk, tt.wantOk)
			}
			if gotPath != tt.wantPath {
				t.Fatalf("outputSubPath() path = %q, want %q", gotPath, tt.wantPath)
			}
		})
	}
}

// helper to find gather container in a job
func findGatherContainerInJob(t *testing.T, job *batchv1.Job) v1.Container {
	t.Helper()
	for _, c := range job.Spec.Template.Spec.Containers {
		if c.Name == gatherContainerName {
			return c
		}
	}
	t.Fatalf("gather container not found in job")
	return v1.Container{}
}

// helper to find upload container in a job
func findUploadContainerInJob(t *testing.T, job *batchv1.Job) v1.Container {
	t.Helper()
	for _, c := range job.Spec.Template.Spec.Containers {
		if c.Name == uploadContainerName {
			return c
		}
	}
	t.Fatalf("upload container not found in job")
	return v1.Container{}
}

// helper to map env name->value
func envValues(container v1.Container) map[string]string {
	m := make(map[string]string)
	for _, e := range container.Env {
		m[e.Name] = e.Value
	}
	return m
}

func Test_gatherCommand_scriptContract(t *testing.T) {
	container := getGatherContainer("img", false, 300*time.Second, nil, "", nil, nil, nil, "", nil)
	gatherCmd := container.Command[2]

	if !strings.Contains(gatherCmd, "set -o pipefail") {
		t.Fatal("gatherCommand must include pipefail to prevent tee from masking gather exit codes")
	}
	if !strings.Contains(gatherCmd, "${PIPESTATUS[0]}") {
		t.Fatal("gatherCommand must use PIPESTATUS[0] to capture the gather exit code, not tee's exit code")
	}
	if !strings.Contains(gatherCmd, "exit $status") {
		t.Fatal("gatherCommand must propagate non-zero exit codes via exit $status")
	}
	if strings.Contains(gatherCmd, "124 || $status -eq 137") {
		t.Fatal("gatherCommand must not have a timeout special-case block; 124/137 should fall through to the non-zero exit path")
	}
	if !strings.Contains(gatherCmd, "rm -f "+gatherSuccessMarkerPath+"\n  exit $status") {
		t.Fatalf("gatherCommand non-zero branch must rm -f the success marker before exit $status, got:\n%s", gatherCmd)
	}
	pidWrite := "echo $$ > " + gatherPidPath
	pidIdx := strings.Index(gatherCmd, pidWrite)
	trapIdx := strings.Index(gatherCmd, "trap ")
	if pidIdx < 0 {
		t.Fatalf("gatherCommand must write wrapper PID via %q, got:\n%s", pidWrite, gatherCmd)
	}
	if trapIdx < 0 || pidIdx > trapIdx {
		t.Fatalf("gatherCommand must write PID before installing EXIT trap (pidIdx=%d trapIdx=%d), got:\n%s", pidIdx, trapIdx, gatherCmd)
	}
}

func Test_uploadCommand_gatherGateModes(t *testing.T) {
	t.Setenv(DefaultMustGatherImageEnv, "quay.io/foo/bar/must-gather:latest")

	tests := []struct {
		name           string
		mg             mustgatherv1.MustGather
		expectGate     bool
		checkSkipOrder bool
	}{
		{
			name: "sftp",
			mg: mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: "ns"},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					UploadTarget: &mustgatherv1.UploadTargetSpec{
						Type: mustgatherv1.UploadTypeSFTP,
						SFTP: &mustgatherv1.SFTPSpec{
							CaseID: "1234",
							Host:   ptr.To("sftp.example.com"),
							CaseManagementAccountSecretRef: v1.LocalObjectReference{
								Name: "case-mgmt-secret",
							},
						},
					},
				},
			},
			expectGate:     true,
			checkSkipOrder: true,
		},
		{
			name: "obfuscate_only",
			mg: mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: "ns"},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					Obfuscate: &mustgatherv1.ObfuscateConfig{
						Enabled: ToPtr(true),
					},
				},
			},
			expectGate: true,
		},
		{
			name: "source",
			mg: mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: "ns"},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					Obfuscate: &mustgatherv1.ObfuscateConfig{
						Enabled: ToPtr(true),
						Source: &mustgatherv1.PersistentVolumeConfig{
							Claim: mustgatherv1.PersistentVolumeClaimReference{Name: "existing-pvc"},
						},
					},
				},
			},
			expectGate: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := getJobTemplate("img", "operator-image", tt.mg, "", "must-gather.local.test.20240101T120000Z.000001")
			upload := findUploadContainerInJob(t, job)
			uploadCmd := upload.Command[2]

			if tt.expectGate {
				if !strings.Contains(uploadCmd, gatherCompletionMarkerPath) {
					t.Fatalf("upload command must check for gather completion marker at %s, got:\n%s", gatherCompletionMarkerPath, uploadCmd)
				}
				if !strings.Contains(uploadCmd, gatherPidPath) {
					t.Fatalf("upload command must check for gather PID file at %s, got:\n%s", gatherPidPath, uploadCmd)
				}
				if !strings.Contains(uploadCmd, "/proc/") {
					t.Fatalf("upload command must check /proc/$pid for hard-kill detection, got:\n%s", uploadCmd)
				}
				if !strings.Contains(uploadCmd, "seen_live") {
					t.Fatalf("upload command must track seen_live before honoring PID-gone, got:\n%s", uploadCmd)
				}
				if !strings.Contains(uploadCmd, gatherSuccessMarkerPath) {
					t.Fatalf("upload command must check for gather success marker at %s, got:\n%s", gatherSuccessMarkerPath, uploadCmd)
				}
				if tt.checkSkipOrder {
					if !strings.Contains(uploadCmd, "Skipping upload") {
						t.Fatal("upload command must log a message when skipping upload due to missing success marker")
					}
					if !strings.Contains(uploadCmd, "exit 1") {
						t.Fatal("upload command must exit 1 when gather success marker is missing")
					}
					markerCheckIdx := strings.Index(uploadCmd, gatherSuccessMarkerPath)
					uploadCallIdx := strings.Index(uploadCmd, "/usr/local/bin/upload")
					if markerCheckIdx > uploadCallIdx {
						t.Fatal("marker check must occur before the upload script call")
					}
				}
				return
			}

			if strings.Contains(uploadCmd, gatherSuccessMarkerPath) {
				t.Fatal("source mode must not check for gather success marker (no gather container)")
			}
			if strings.Contains(uploadCmd, gatherCompletionMarkerPath) {
				t.Fatal("source mode must not check for gather completion marker (no gather container)")
			}
			if !strings.Contains(uploadCmd, uploadCommandDirect) {
				t.Fatal("source mode must use direct upload command")
			}
		})
	}
}

func Test_suffixes_markerSemantics(t *testing.T) {
	tests := []struct {
		name   string
		suffix string
	}{
		{"gatherSuccessMarkerSuffix", gatherSuccessMarkerSuffix},
		{"obfuscateChownSuffix", obfuscateChownSuffix},
	}

	for _, tt := range tests {
		t.Run(tt.name+"_success_creates_marker", func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), ".gather-success")
			script := strings.ReplaceAll(tt.suffix, gatherSuccessMarkerPath, marker)
			cmd := exec.Command("bash", "-c", "true\n"+script) //nolint:gosec // script is a package constant, not user input
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("expected exit 0, got %v: %s", err, out)
			}
			if _, statErr := os.Stat(marker); statErr != nil {
				t.Fatal("success marker should exist after successful gather")
			}
		})
		t.Run(tt.name+"_failure_removes_marker", func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), ".gather-success")
			if err := os.WriteFile(marker, nil, 0600); err != nil {
				t.Fatal(err)
			}
			script := strings.ReplaceAll(tt.suffix, gatherSuccessMarkerPath, marker)
			cmd := exec.Command("bash", "-c", "false\n"+script) //nolint:gosec // script is a package constant, not user input
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected non-zero exit, got 0: %s", out)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatal("success marker must be removed after failed gather")
			}
		})
	}
}

func runShellForTest(t *testing.T, command *exec.Cmd) (int, string) {
	t.Helper()
	output, err := command.CombinedOutput()
	if err == nil {
		return 0, string(output)
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("run shell command: %v: %s", err, output)
	}
	return exitErr.ExitCode(), string(output)
}

// writeExecutableFixture writes a script at path with mode 0600 then chmods to 0700
// so gosec G306 is satisfied while keeping the file executable for shell tests.
func writeExecutableFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestGatherCommandExecutesWithOriginalExitCodeAndFreshMarkers(t *testing.T) {
	for _, tt := range []struct {
		name     string
		exitCode int
	}{
		{name: "success", exitCode: 0},
		{name: "failure", exitCode: 42},
		{name: "timeout_124", exitCode: 124},
		{name: "timeout_137", exitCode: 137},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			fakeGather := filepath.Join(dir, "fake-gather")
			writeExecutableFixture(t, fakeGather, fmt.Sprintf("#!/bin/bash\nexit %d\n", tt.exitCode))
			successMarker := filepath.Join(dir, ".gather-success")
			completionMarker := filepath.Join(dir, ".gather-complete")
			pidFile := filepath.Join(dir, ".gather.pid")
			for _, marker := range []string{successMarker, completionMarker, pidFile} {
				if err := os.WriteFile(marker, []byte("stale"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			container := getGatherContainer("img", false, 30*time.Second, nil, "", nil, nil, nil, "", nil)
			script := strings.ReplaceAll(container.Command[2], "/usr/bin/gather", fakeGather)
			script = strings.ReplaceAll(script, volumeMountPath, dir)
			gotCode, output := runShellForTest(t, exec.Command("bash", "-c", script)) //nolint:gosec // generated script and temporary fixture
			if gotCode != tt.exitCode {
				t.Fatalf("gather exit code = %d, want %d: %s", gotCode, tt.exitCode, output)
			}
			completion, err := os.ReadFile(completionMarker)
			if err != nil || len(completion) != 0 {
				t.Fatalf("completion marker should be replaced on exit, content=%q, err=%v", completion, err)
			}
			pidContent, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatalf("PID file should exist after gather runs: %v", err)
			}
			if string(pidContent) == "stale" {
				t.Fatal("PID file should be overwritten with the wrapper PID, not remain stale")
			}
			_, err = os.Stat(successMarker)
			if tt.exitCode == 0 && err != nil {
				t.Fatalf("successful gather should write success marker: %v", err)
			}
			if tt.exitCode != 0 && !os.IsNotExist(err) {
				t.Fatalf("failed gather should remove stale success marker, stat err=%v", err)
			}
		})
	}
}

func TestCustomGatherCommandPreservesArgsAndExitCode(t *testing.T) {
	for _, exitCode := range []int{0, 17} {
		t.Run(strconv.Itoa(exitCode), func(t *testing.T) {
			dir := t.TempDir()
			fakeGather := filepath.Join(dir, "fake-custom-gather")
			writeExecutableFixture(t, fakeGather, "#!/bin/bash\nprintf '%s' \"$1\" > \"$2\"\nexit \"$3\"\n")
			argsFile := filepath.Join(dir, "args")
			container := getGatherContainer("img", false, 30*time.Second, nil, "", nil,
				[]string{fakeGather}, []string{"two words", argsFile, strconv.Itoa(exitCode)}, "", nil)
			commandArgs := append(append([]string{}, container.Command[1:]...), container.Args...)
			commandArgs[1] = strings.ReplaceAll(commandArgs[1], volumeMountPath, dir)
			gotCode, output := runShellForTest(t, exec.Command(container.Command[0], commandArgs...)) //nolint:gosec // generated command and temporary fixture
			if gotCode != exitCode {
				t.Fatalf("custom gather exit code = %d, want %d: %s", gotCode, exitCode, output)
			}
			args, err := os.ReadFile(argsFile)
			if err != nil || string(args) != "two words" {
				t.Fatalf("custom gather args = %q, err=%v", args, err)
			}
			if _, err := os.Stat(filepath.Join(dir, ".gather-complete")); err != nil {
				t.Fatalf("custom gather completion marker: %v", err)
			}
			_, err = os.Stat(filepath.Join(dir, ".gather-success"))
			if exitCode == 0 && err != nil {
				t.Fatalf("successful custom gather should write success marker: %v", err)
			}
			if exitCode != 0 && !os.IsNotExist(err) {
				t.Fatalf("failed custom gather should not write success marker, stat err=%v", err)
			}
		})
	}
}

func TestUploadCommandExecutesOnlyAfterWaitAndGatherSuccess(t *testing.T) {
	for _, tt := range []struct {
		name             string
		completionMarker bool
		successMarker    bool
		wantExit         int
		wantUpload       bool
	}{
		{name: "gather_succeeded", completionMarker: true, successMarker: true, wantExit: 0, wantUpload: true},
		{name: "gather_failed", completionMarker: true, successMarker: false, wantExit: 1, wantUpload: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			upload := filepath.Join(dir, "upload")
			called := filepath.Join(dir, "upload-called")
			writeExecutableFixture(t, upload, "#!/bin/bash\nprintf called > "+strconv.Quote(called)+"\n")
			completionMarker := filepath.Join(dir, ".gather-complete")
			if tt.completionMarker {
				if err := os.WriteFile(completionMarker, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			successMarker := filepath.Join(dir, ".gather-success")
			if tt.successMarker {
				if err := os.WriteFile(successMarker, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			pidFile := filepath.Join(dir, ".gather.pid")
			script := strings.ReplaceAll(uploadCommand, "/usr/local/bin/upload", upload)
			script = strings.ReplaceAll(script, gatherCompletionMarkerPath, completionMarker)
			script = strings.ReplaceAll(script, gatherPidPath, pidFile)
			script = strings.ReplaceAll(script, gatherSuccessMarkerPath, successMarker)
			gotCode, output := runShellForTest(t, exec.Command("bash", "-c", script)) //nolint:gosec // generated script and temporary fixtures
			if gotCode != tt.wantExit {
				t.Fatalf("upload gate exit code = %d, want %d: %s", gotCode, tt.wantExit, output)
			}
			_, err := os.Stat(called)
			if (err == nil) != tt.wantUpload {
				t.Fatalf("upload invoked=%t, want %t; stat err=%v; output=%s", err == nil, tt.wantUpload, err, output)
			}
		})
	}
}

func TestUploadCommandHardKillRequiresSeenLivePID(t *testing.T) {
	t.Run("hard_kill_after_seen_live", func(t *testing.T) {
		dir := t.TempDir()
		upload := filepath.Join(dir, "upload")
		called := filepath.Join(dir, "upload-called")
		writeExecutableFixture(t, upload, "#!/bin/bash\nprintf called > "+strconv.Quote(called)+"\n")
		completionMarker := filepath.Join(dir, ".gather-complete")
		successMarker := filepath.Join(dir, ".gather-success")
		pidFile := filepath.Join(dir, ".gather.pid")

		sleepCmd := exec.Command("sleep", "30")
		if err := sleepCmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sleepCmd.Process.Kill() }()
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(sleepCmd.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}

		script := strings.ReplaceAll(uploadCommand, "/usr/local/bin/upload", upload)
		script = strings.ReplaceAll(script, gatherCompletionMarkerPath, completionMarker)
		script = strings.ReplaceAll(script, gatherPidPath, pidFile)
		script = strings.ReplaceAll(script, gatherSuccessMarkerPath, successMarker)
		script = strings.ReplaceAll(script, "sleep 5", "sleep 0")

		done := make(chan struct {
			code   int
			output string
		}, 1)
		go func() {
			code, output := runShellForTest(t, exec.Command("bash", "-c", script)) //nolint:gosec // generated script and temporary fixtures
			done <- struct {
				code   int
				output string
			}{code, output}
		}()

		// Allow one loop iteration so seen_live becomes 1, then kill the gather PID.
		time.Sleep(50 * time.Millisecond)
		if err := sleepCmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_, _ = sleepCmd.Process.Wait()

		result := <-done
		if result.code != 1 {
			t.Fatalf("upload gate exit code = %d, want 1: %s", result.code, result.output)
		}
		if !strings.Contains(result.output, "exited without completion marker") {
			t.Fatalf("expected PID-gone log after seen_live, got: %s", result.output)
		}
		if _, err := os.Stat(called); err == nil {
			t.Fatal("upload must not run when success marker is absent after hard kill")
		}
	})

	t.Run("pid_never_seen_live_does_not_false_break", func(t *testing.T) {
		dir := t.TempDir()
		upload := filepath.Join(dir, "upload")
		called := filepath.Join(dir, "upload-called")
		writeExecutableFixture(t, upload, "#!/bin/bash\nprintf called > "+strconv.Quote(called)+"\n")
		completionMarker := filepath.Join(dir, ".gather-complete")
		successMarker := filepath.Join(dir, ".gather-success")
		pidFile := filepath.Join(dir, ".gather.pid")
		if err := os.WriteFile(pidFile, []byte("99999999"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Bound the wait: after a few loops with a never-live PID, create the
		// completion marker so the script can exit. It must not take the PID-gone branch.
		script := strings.ReplaceAll(uploadCommand, "/usr/local/bin/upload", upload)
		script = strings.ReplaceAll(script, gatherCompletionMarkerPath, completionMarker)
		script = strings.ReplaceAll(script, gatherPidPath, pidFile)
		script = strings.ReplaceAll(script, gatherSuccessMarkerPath, successMarker)
		script = strings.ReplaceAll(script, "sleep 5", "sleep 0")
		bounded := fmt.Sprintf(
			"loops=0\n%s",
			strings.Replace(
				script,
				"while true; do",
				"while true; do\n  loops=$((loops+1))\n  if [ \"$loops\" -ge 3 ]; then touch "+strconv.Quote(completionMarker)+"; fi",
				1,
			),
		)

		gotCode, output := runShellForTest(t, exec.Command("bash", "-c", bounded)) //nolint:gosec // generated script and temporary fixtures
		if gotCode != 1 {
			t.Fatalf("upload gate exit code = %d, want 1 (no success marker): %s", gotCode, output)
		}
		if strings.Contains(output, "exited without completion marker") {
			t.Fatalf("must not take PID-gone branch when PID was never observed live, got: %s", output)
		}
		if _, err := os.Stat(called); err == nil {
			t.Fatal("upload must not run without success marker")
		}
	})
}
