//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	ginkgotypes "github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"
	"github.com/openshift/must-gather-operator/test/library"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

const (
	jUnitOutputFilename = "junit-must-gather-operator-e2e-test.xml"
)

var (
	loader library.DynamicResourceLoader
	cfg    *rest.Config
	ns     *corev1.Namespace
)

func getTestDir() string {
	// test is running in an OpenShift CI Prow job
	if os.Getenv("OPENSHIFT_CI") == "true" {
		return os.Getenv("ARTIFACT_DIR")
	}
	// not running in a CI job
	return "/tmp"
}

// TestMustGatherOperator is the test entrypoint for e2e tests.
func TestMustGatherOperator(t *testing.T) {
	suiteConfig, reporterConfig := GinkgoConfiguration()
	artifactOnly, err := selectsOnlySFTPArtifacts(suiteConfig.LabelFilter)
	if err != nil {
		t.Fatalf("invalid Ginkgo label filter: %v", err)
	}
	image := strings.TrimSpace(os.Getenv(verifierImageEnv))
	required := artifactOnly || os.Getenv(verifierRequiredEnv) == "true"
	if (required || image != "") && !digestPinnedImage.MatchString(image) {
		t.Fatalf("%s must be a digest-pinned image reference for SFTP artifact verification", verifierImageEnv)
	}
	uploadImage := strings.TrimSpace(os.Getenv(expectedUploadImageEnv))
	if (required || image != "" || uploadImage != "") && !digestPinnedImage.MatchString(uploadImage) {
		t.Fatalf("%s must be a digest-pinned upload image reference for SFTP artifact verification", expectedUploadImageEnv)
	}
	RegisterFailHandler(Fail)
	if _, ok := os.LookupEnv("DISABLE_JUNIT_REPORT"); !ok {
		reporterConfig.JUnitReport = filepath.Join(getTestDir(), jUnitOutputFilename)
	}
	RunSpecs(t, "support-log-gather e2e suite", suiteConfig, reporterConfig)
}

func selectsOnlySFTPArtifacts(expression string) (bool, error) {
	match, err := ginkgotypes.ParseLabelFilter(strings.TrimSpace(expression))
	if err != nil {
		return false, err
	}
	// The SFTP artifact cases are the only labeled specs in this suite.
	return match([]string{verifierSpecLabel}) && !match(nil), nil
}

var _ = BeforeSuite(func() {
	var err error
	cfg, err = config.GetConfig()
	Expect(err).NotTo(HaveOccurred())

	By("creating dynamic resources client")
	loader = library.NewDynamicResourceLoader(context.TODO(), GinkgoT())

})
