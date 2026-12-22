package agent

import (
	"fmt"
	"os"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

var (
	k8sClient client.Client
	cfg       *rest.Config
)

func TestMain(m *testing.M) {
	code, err := runSuite(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(code)
}

func runSuite(m *testing.M) (int, error) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 0, err
	}
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		return 0, err
	}
	env := testenv.New(testenv.Options{CRDPaths: testenv.CRDPaths()[:1], DisableAdmission: []string{"TaintNodesByCondition"}})
	restConfig, err := env.Start()
	if err != nil {
		return 0, err
	}
	defer func() { _ = env.Stop() }()
	cfg = restConfig
	c, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return 0, err
	}
	k8sClient = c
	return m.Run(), nil
}
