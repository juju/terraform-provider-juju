// Copyright 2023 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package provider

import (
	"context"
	"crypto/x509"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/juju/terraform-provider-juju/internal/juju"
	internaltesting "github.com/juju/terraform-provider-juju/internal/testing"
)

const (
	TestProviderStableVersion = "2.3.1"
	// TestProviderPreV1Version is a v0.x release used to test upgrading state
	// written before resources referenced models by UUID.
	TestProviderPreV1Version = "0.20.0"
	isJaasEnvKey             = "IS_JAAS"
)

var offeringControllersMapElemsType = map[string]attr.Type{
	JujuController:   types.StringType,
	JujuUsername:     types.StringType,
	JujuPassword:     types.StringType,
	JujuCACert:       types.StringType,
	JujuClientID:     types.StringType,
	JujuClientSecret: types.StringType,
}

var offeringControllersMapType = types.MapType{
	ElemType: types.ObjectType{
		AttrTypes: offeringControllersMapElemsType,
	},
}

// providerFactories are used to instantiate the Framework provider during
// acceptance testing.
var frameworkProviderFactories map[string]func() (tfprotov6.ProviderServer, error)

// Provider makes a separate provider available for tests.
// Note that testAccPreCheck needs to invoked before use.
var Provider provider.Provider

// TestClient is needed for any resource to be able to use Juju client in
// custom checkers for their tests (e.g. resource_model_test)
var TestClient *juju.Client

// TestK8sClientset is a kubernetes clientset for the test cluster. It is
// only set when running against microk8s. Other tests can use it to inspect
// k8s resources (e.g. image pull secrets) created by Juju.
var TestK8sClientset *kubernetes.Clientset

// setupAccTestsOnce ensures that any setup needed for acceptance tests
// is only done once.
var setupAccTestsOnce sync.Once

func init() {
	config := ProviderConfiguration{defaultDestroyTimeout: 5 * time.Minute}
	Provider = NewJujuProvider("dev", config)

	frameworkProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
		"juju": providerserver.NewProtocol6WithError(NewJujuProvider("dev", config)),
	}
}

// SkipJAAS should be called at the top of any tests that are not appropriate to
// run against JAAS. These include things like Juju access related tests where a
// JAAS specific resource is available.
func SkipJAAS(t *testing.T) {
	if _, ok := os.LookupEnv("IS_JAAS"); ok {
		t.Skip("Skipping test when running against JAAS")
	}
}

// OnlyCrossController should be called at the top of any tests that are
// specific to cross-controller functionality.
func OnlyCrossController(t *testing.T) {
	if _, ok := os.LookupEnv("CROSS_CONTROLLERS_TESTS"); !ok {
		t.Skip("Skipping cross-controller specific test")
	}
}

func isJAAS() bool {
	_, ok := os.LookupEnv(isJaasEnvKey)
	return ok
}

// SkipJaasGroupTests should be called at the top of JAAS group
// tests to allow skipping them via SKIP_JAAS_GROUP_TEST.
func SkipJaasGroupTests(t *testing.T) {
	if _, ok := os.LookupEnv("SKIP_JAAS_GROUP_TEST"); ok {
		t.Skip("Skipping JAAS group test, SKIP_JAAS_GROUP_TEST is set")
	}
}

// jaasGroupsEnabled reports whether JAAS group support should be
// exercised; set SKIP_JAAS_GROUP_TEST to disable group coverage.
func jaasGroupsEnabled() bool {
	_, ok := os.LookupEnv("SKIP_JAAS_GROUP_TEST")
	return !ok
}

// checksIf runs the given checks only when cond is true, allowing
// tests to drop assertions for features disabled in the environment.
func checksIf(cond bool, checks ...resource.TestCheckFunc) resource.TestCheckFunc {
	if !cond {
		return func(*terraform.State) error { return nil }
	}
	return resource.ComposeTestCheckFunc(checks...)
}

// OnlyTestAgainstJAAS should be called at the top of any tests that are not
// appropriate to run against a Juju controller. This includes tests for all JAAS
// specific resources where only JAAS implements the necessary API methods.
func OnlyTestAgainstJAAS(t *testing.T) {
	if _, ok := os.LookupEnv("IS_JAAS"); !ok {
		t.Skip("Skipping JAAS specific test against Juju")
	}
}

// SkipAgainstJuju4 should be called at the top of any tests
// that are not appropriate to run against Juju 4.
func SkipAgainstJuju4(t *testing.T) {
	agentVersion := os.Getenv(TestJujuAgentVersion)
	if agentVersion == "" {
		t.Errorf("%s is not set", TestJujuAgentVersion)
	} else if internaltesting.CompareVersions(agentVersion, "4.0.0") >= 0 {
		t.Skipf("%s is not set or is above 4.0.0", TestJujuAgentVersion)
	}
}

// jujuExternalHostname returns the juju-external-hostname config line for use
// in Terraform HCL templates. In Juju < 4.0 this config is an implicit config and
// it's required to expose an application.
// In Juju 4.0+ it must be omitted, so an empty string is returned instead.
func jujuExternalHostname() string {
	agentVersion := os.Getenv(TestJujuAgentVersion)
	if agentVersion != "" && internaltesting.CompareVersions(agentVersion, "4.0.0") >= 0 {
		return ""
	}
	return `juju-external-hostname="myhostname"`
}

func TestProviderConfigure(t *testing.T) {
	testAccPreCheck(t)
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	confResp := configureProvider(t, jujuProvider)
	assert.Equal(t, confResp.Diagnostics.HasError(), false)
}

func TestProviderConfigureUsernameFromEnv(t *testing.T) {
	SkipJAAS(t)
	testAccPreCheck(t)
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	userNameValue := "the-username"
	t.Setenv(JujuUsernameEnvKey, userNameValue)

	confResp := configureProvider(t, jujuProvider)
	// This is a live test, expect that the client connection will fail.
	assert.Equal(t, confResp.Diagnostics.HasError(), true)
	err := confResp.Diagnostics.Errors()[0]
	assert.Equal(t, diag.SeverityError, err.Severity())
	assert.Equal(t, "invalid entity name or password (unauthorized access)", err.Detail())
}

func TestProviderConfigurePasswordFromEnv(t *testing.T) {
	SkipJAAS(t)
	testAccPreCheck(t)
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	passwordValue := "the-password"
	t.Setenv(JujuPasswordEnvKey, passwordValue)
	confResp := configureProvider(t, jujuProvider)
	// This is a live test, expect that the client connection will fail.
	assert.Equal(t, confResp.Diagnostics.HasError(), true)
	err := confResp.Diagnostics.Errors()[0]
	assert.Equal(t, diag.SeverityError, err.Severity())
	assert.Equal(t, "invalid entity name or password (unauthorized access)", err.Detail())
}

func TestProviderConfigureClientIDAndSecretFromEnv(t *testing.T) {
	SkipJAAS(t)
	testAccPreCheck(t)
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	emptyValue := ""
	t.Setenv(JujuUsernameEnvKey, emptyValue)
	t.Setenv(JujuPasswordEnvKey, emptyValue)

	clientIDValue := "test-client-id"
	t.Setenv(JujuClientIDEnvKey, clientIDValue)
	clientSecretValue := "test-client-secret"
	t.Setenv(JujuClientSecretEnvKey, clientSecretValue)

	confResp := configureProvider(t, jujuProvider)
	// This is a live test, expect that the client connection will fail.
	assert.Equal(t, confResp.Diagnostics.HasError(), true)
	err := confResp.Diagnostics.Errors()[0]
	assert.Equal(t, diag.SeverityError, err.Severity())
	assert.Equal(t, "this version of Juju does not support login from old clients (not supported) (not supported)", err.Detail())
}

func TestCheckClientErrCertificate(t *testing.T) {
	hostnameErr := x509.HostnameError{
		Certificate: &x509.Certificate{DNSNames: []string{"controller.example"}},
		Host:        "other.example",
	}
	for _, test := range []struct {
		name string
		err  error
	}{
		{"hostname mismatch", hostnameErr},
		{"unknown authority", x509.UnknownAuthorityError{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			diags := checkClientErr(fmt.Errorf("connecting: %w", test.err), juju.ControllerConfiguration{})

			require.Len(t, diags.Errors(), 1)
			assert.Equal(t, test.err.Error(), diags.Errors()[0].Summary())
		})
	}
}

func TestProviderConfigureAddresses(t *testing.T) {
	testAccPreCheck(t)
	os.Setenv("JUJU_CONNECTION_TIMEOUT", "1") // 1s timeout
	defer os.Unsetenv("JUJU_CONNECTION_TIMEOUT")
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	// This IP is from a test network that should never be routed. https://www.rfc-editor.org/rfc/rfc5737#section-3
	t.Setenv(JujuControllerEnvKey, "127.0.0.1:1")
	confResp := configureProvider(t, jujuProvider)
	// This is a live test, expect that the client connection will fail.
	assert.Equal(t, confResp.Diagnostics.HasError(), true)
	err := confResp.Diagnostics.Errors()[0]
	assert.Equal(t, diag.SeverityError, err.Severity())
	assert.Equal(t, "Connection error, please check the controller_addresses property set on the provider", err.Detail())
}

// This is a valid certificate allowing the client to attempt a connection but failing certificate validation
const (
	invalidCA = "-----BEGIN CERTIFICATE-----\nMIIDazCCAlOgAwIBAgIULHtYyq/mjGAaZTTFcfd4Dmi6LtkwDQYJKoZIhvcNAQEL\nBQAwRTELMAkGA1UEBhMCQVUxEzARBgNVBAgMClNvbWUtU3RhdGUxITAfBgNVBAoM\nGEludGVybmV0IFdpZGdpdHMgUHR5IEx0ZDAeFw0yMjA2MjQxNTQzMTFaFw0yMjA3\nMjQxNTQzMTFaMEUxCzAJBgNVBAYTAkFVMRMwEQYDVQQIDApTb21lLVN0YXRlMSEw\nHwYDVQQKDBhJbnRlcm5ldCBXaWRnaXRzIFB0eSBMdGQwggEiMA0GCSqGSIb3DQEB\nAQUAA4IBDwAwggEKAoIBAQCgSrxunimy/Nig3y5mAUtc3quvJI7MVdlWrhhWcNP4\nacF6bsAYDMa02Praf3pUBkyU9Fe83nalcimVO1NO18/FvKK4ZYuwQi4B+Rx1ltF/\nZx5czxrH+kb9FsZJNAtxbAo0hT9rusuCd1m0zhzSOZCTWkmguDew41IQHUtW7Wgy\nM0TlmrCzJkf2w+GwmhxFbJLR37b7N2ylyrFyuLTEKSMAxSw7k4+Djqgat5NdVGmo\niTZST86Br9Xg+goVjFTHxj/f84OaazM6DhyIdizyntkIV6nZVxZmhisO9iWk41Q/\noPeN4ZYUCe+VpZoZShMZ7H281tOYfgCOP2IHyQxxwLQBAgMBAAGjUzBRMB0GA1Ud\nDgQWBBS1ziAYMPkbTHaOfgpKlX70/wkusDAfBgNVHSMEGDAWgBS1ziAYMPkbTHaO\nfgpKlX70/wkusDAPBgNVHRMBAf8EBTADAQH/MA0GCSqGSIb3DQEBCwUAA4IBAQAN\n76z4TTrH5Wj7nPBROyx9Ab3TCF+gSqi2lhxCo5obtdAUdnfsbTtIGH82Ayduz13R\nvWcqn0EXgi2jJ8fMQxujalBwqhw2BPLgXPhIlR8/IcvUp9CIQA3FasvqNrSrfUzJ\ntO9oA3LG5EGnlxeDS5ehkx/bAOQl4yz70Vh+xssU/E5T74Zb8Kgf8uSZbj2jbRh7\nBC4qYzO7jVFOLkIWUjIeKlE2iG3OJnb17NMuODApPLyRslKvRyxwITtWr/jhaTNQ\n4L64mCtPPU2bMLScqsEYDOx237na8m9Xej6MOGb1D4noe59ML/4IwCmG2iK982mQ\n2zpE+UCo97FGq4kDK6bc\n-----END CERTIFICATE-----\n"
)

// TODO: find an alternative way of running test on Mac
func TestProviderConfigurex509FromEnv(t *testing.T) {
	SkipJAAS(t)
	if runtime.GOOS == "darwin" {
		//Due to a bug in Go this test does not work on darwin OS
		//https://github.com/golang/go/issues/52010
		t.Skip("This test does not work on MacOS")
	}
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	t.Setenv(JujuCACertEnvKey, invalidCA)
	confResp := configureProvider(t, jujuProvider)
	// This is a live test, expect that the client connection will fail.
	assert.Equal(t, confResp.Diagnostics.HasError(), true)
	err := confResp.Diagnostics.Errors()[0]
	assert.Equal(t, diag.SeverityError, err.Severity())
	assert.Equal(t, "Verify the ca_certificate property set on the provider", err.Detail())
	assert.Equal(t, "x509: certificate signed by unknown authority", err.Summary())
}

func TestProviderConfigurex509InvalidFromEnv(t *testing.T) {
	SkipJAAS(t)
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	//Set the CA to the invalid one above
	//Juju will ignore the system trust store if we set the CA property
	t.Setenv(JujuCACertEnvKey, invalidCA)
	t.Setenv("JUJU_CA_CERT_FILE", "")
	confResp := configureProvider(t, jujuProvider)
	// This is a live test, expect that the client connection will fail.
	assert.Equal(t, confResp.Diagnostics.HasError(), true)
	err := confResp.Diagnostics.Errors()[0]
	assert.Equal(t, diag.SeverityError, err.Severity())
	assert.Equal(t, "Verify the ca_certificate property set on the provider", err.Detail())
	assert.Equal(t, "x509: certificate signed by unknown authority", err.Summary())
}

func TestProviderAllowsEmptyCACert(t *testing.T) {
	SkipJAAS(t)
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	//Set the CA cert to be empty and check that the provider still tries to connect.
	t.Setenv(JujuCACertEnvKey, "")
	t.Setenv("JUJU_CA_CERT_FILE", "")
	confResp := configureProvider(t, jujuProvider)
	// This is a live test, expect that the client connection will fail.
	assert.Equal(t, confResp.Diagnostics.HasError(), true)
	err := confResp.Diagnostics.Errors()[0]
	assert.Equal(t, diag.SeverityError, err.Severity())
	assert.Equal(t, "The ca_certificate provider property is not set and the Juju certificate authority is not trusted by your system", err.Detail())
	assert.Contains(t, err.Summary(), "x509: ")
}

func TestProviderSetWarnOnDeletionErrors(t *testing.T) {
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	t.Setenv(SkipFailedDeletionEnvKey, "false")
	confResp := configureProvider(t, jujuProvider)
	providerData, ok := confResp.ResourceData.(juju.ProviderData)
	require.Truef(t, ok, "ResourceData, not of type juju ProviderData")
	require.NotNil(t, providerData)

	assert.Equal(t, providerData.Config.SkipFailedDeletion, false)

	t.Setenv(SkipFailedDeletionEnvKey, "true")
	confResp = configureProvider(t, jujuProvider)
	providerData, ok = confResp.ResourceData.(juju.ProviderData)
	require.Truef(t, ok, "ResourceData, not of type juju client")
	require.NotNil(t, providerData)

	assert.Equal(t, providerData.Config.SkipFailedDeletion, true)
}

func testAccPreCheck(t *testing.T) {
	setupAccTestsOnce.Do(func() {
		setupAcceptanceTests(t)
	})
}

// setupAccK8sTestsOnce ensures the k8s clientset is only created once.
var setupAccK8sTestsOnce sync.Once

// testAccPreCheckWithK8s is like testAccPreCheck but also ensures a kubernetes
// clientset is available for tests that need to inspect k8s resources (e.g.
// image pull secrets created by Juju for private registry applications).
// It requires having `~/microk8s-config.yaml` available with the kubeconfig.
func testAccPreCheckWithK8s(t *testing.T) {
	testAccPreCheck(t)
	setupAccK8sTestsOnce.Do(func() {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatalf("failed to get home dir: %v", err)
		}
		kubeconfigPath := home + "/microk8s-config.yaml"
		restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
		if err != nil {
			t.Fatalf("failed to build k8s config from %q: %v", kubeconfigPath, err)
		}
		TestK8sClientset, err = kubernetes.NewForConfig(restConfig)
		if err != nil {
			t.Fatalf("failed to create k8s clientset: %v", err)
		}
	})
}

func setupAcceptanceTests(t *testing.T) {
	if TestClient != nil {
		return
	}
	if val, ok := os.LookupEnv(isJaasEnvKey); ok && val == "true" {
		validateJAASTestConfig(t)
	} else {
		validateJujuTestConfig(t)
	}
	confResp := configureProvider(t, Provider)
	require.Equal(t, confResp.Diagnostics.HasError(), false, fmt.Sprintf("provider configuration failed: %v", confResp.Diagnostics.Errors()))
	providerData, ok := confResp.ResourceData.(juju.ProviderData)
	require.Truef(t, ok, "ResourceData, not of type ProviderData")
	TestClient = providerData.Client

	// Disable OS updates to speed up tests.
	clouds, err := TestClient.Clouds.ListClouds(t.Context())
	if err != nil {
		t.Fatalf("failed to list clouds: %v", err)
	}
	for _, cloud := range clouds {
		err := TestClient.Models.SetModelDefaults(t.Context(), cloud, "", map[string]any{
			"enable-os-upgrade":        false,
			"enable-os-refresh-update": false,
		})
		if err != nil {
			t.Fatalf("failed to set model defaults: %v", err)
		}
	}

	createCloudCredential(t)
}

var cloudNameMap = map[string]string{
	"lxd": "localhost",
}

// canonicalCloudName returns the canonical name of the cloud.
// Where the Terraform provider tests uses the name "lxd" for the
// local cloud, the Juju client uses "localhost" for example.
func canonicalCloudName(name string) string {
	val, ok := cloudNameMap[name]
	if ok {
		return val
	}
	return name
}

// createCloudCredential reads a cloud-credential from
// the local client store and re-creates that cloud-credential
// on the controller. If a cloud-credential for the cloud
// under test already exists on the controller, this is a no-op.
// This is useful when running tests as a user that isn't the admin user.
func createCloudCredential(t *testing.T) {
	if TestClient == nil {
		t.Fatal("TestClient is not set")
	}
	cloudName := canonicalCloudName(strings.ToLower(os.Getenv(TestCloudEnvKey)))

	// List controller credentials to bail out early if one already exists.
	controllerCreds, _ := TestClient.Credentials.ListControllerCredentials(t.Context())
	// skip checking the error here, because the controller
	// returns a not found error if no credentials exist
	// and for any other errors we want to continue anyway.
	if controllerCreds != nil {
		for cloud := range controllerCreds.CloudCredentials {
			if cloud == cloudName {
				t.Logf("successfully found cloud-credential in controller for cloud %s", cloudName)
				return
			}
		}
	}

	// List client credentials to check if we have any cloud-credentials.
	clientCreds, err := TestClient.Credentials.ListClientCredentials(t.Context())
	if err != nil {
		t.Fatalf("failed to read cloud-credential from client store: %v", err)
	}
	if len(clientCreds.CloudCredentials[cloudName].AuthCredentials) == 0 {
		t.Fatalf("no cloud-credentials for cloud %q found in client store", cloudName)
	}

	// Create a new credential on the controller using the
	// first available client credential.
	var createCredential juju.CreateCredentialInput
	for credentialName, cred := range clientCreds.CloudCredentials[cloudName].AuthCredentials {
		createCredential.AuthType = string(cred.AuthType())
		createCredential.Attributes = cred.Attributes()
		createCredential.Name = credentialName
		createCredential.CloudName = cloudName
		createCredential.ControllerCredential = true
		break
	}

	_, err = TestClient.Credentials.CreateCredential(t.Context(), createCredential)
	if err != nil {
		t.Fatalf("failed to create controller credential: %v", err)
	}
}

func validateJAASTestConfig(t *testing.T) {
	if v := os.Getenv(JujuClientIDEnvKey); v == "" {
		t.Fatalf("%s must be set for acceptance tests", JujuClientIDEnvKey)
	}
	if v := os.Getenv(JujuClientSecretEnvKey); v == "" {
		t.Fatalf("%s must be set for acceptance tests", JujuClientSecretEnvKey)
	}
}

func validateJujuTestConfig(t *testing.T) {
	if v := os.Getenv(JujuUsernameEnvKey); v == "" {
		t.Fatalf("%s must be set for acceptance tests", JujuUsernameEnvKey)
	}
	if v := os.Getenv(JujuPasswordEnvKey); v == "" {
		t.Fatalf("%s must be set for acceptance tests", JujuPasswordEnvKey)
	}
	if v := os.Getenv(JujuCACertEnvKey); v == "" {
		if v := os.Getenv("JUJU_CA_CERT_FILE"); v != "" {
			t.Logf("reading certificate from: %s", v)
			cert, err := os.ReadFile(v)
			if err != nil {
				t.Fatalf("cannot read file specified by JUJU_CA_CERT_FILE for acceptance tests: %s", err)
			}
			os.Setenv(JujuCACertEnvKey, string(cert))
		} else {
			t.Fatalf("%s must be set for acceptance tests", JujuCACertEnvKey)
		}
	}
}

func configureProvider(t *testing.T, p provider.Provider) provider.ConfigureResponse {
	conf := jujuProviderModel{}
	conf.OfferingControllers = types.MapNull(offeringControllersMapType.ElemType)
	conf.DefaultTimeouts = types.ObjectNull(defaultTimeoutsObjectType.AttrTypes)
	return configureProviderWithModel(t, p, conf)
}

func configureProviderWithModel(t *testing.T, p provider.Provider, conf jujuProviderModel) provider.ConfigureResponse {
	confReq := newConfigureRequest(t, conf)
	confResp := provider.ConfigureResponse{Diagnostics: diag.Diagnostics{}}

	p.Configure(context.Background(), confReq, &confResp)

	return confResp
}

// This test verifies that when the controller-mode flag is set, controller details can be omitted.
func TestProviderConfigureControllerModeWithoutConnectionDetails(t *testing.T) {
	t.Setenv(JujuControllerEnvKey, "")
	t.Setenv(JujuUsernameEnvKey, "")
	t.Setenv(JujuPasswordEnvKey, "")
	t.Setenv(JujuCACertEnvKey, "")
	t.Setenv(JujuClientIDEnvKey, "")
	t.Setenv(JujuClientSecretEnvKey, "")
	t.Setenv("PATH", "")

	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	confResp := configureProviderWithModel(t, jujuProvider, jujuProviderModel{
		ControllerMode:      types.BoolValue(true),
		OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
		DefaultTimeouts:     types.ObjectNull(defaultTimeoutsObjectType.AttrTypes),
	})

	require.False(t, confResp.Diagnostics.HasError(), "unexpected configure error: %v", confResp.Diagnostics.Errors())

	providerData, ok := confResp.ResourceData.(juju.ProviderData)
	require.Truef(t, ok, "ResourceData not of type ProviderData")
	assert.True(t, providerData.Config.ControllerMode)
	assert.Nil(t, providerData.Client)
}

// This test verifies that when the controller-mode flag is set, connection details can be provided.
func TestProviderConfigureControllerModeWithConnectionDetails(t *testing.T) {
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	confResp := configureProviderWithModel(t, jujuProvider, jujuProviderModel{
		ControllerMode:      types.BoolValue(true),
		OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
		DefaultTimeouts:     types.ObjectNull(defaultTimeoutsObjectType.AttrTypes),
	})

	require.False(t, confResp.Diagnostics.HasError(), "unexpected configure error: %v", confResp.Diagnostics.Errors())

	providerData, ok := confResp.ResourceData.(juju.ProviderData)
	require.Truef(t, ok, "ResourceData not of type ProviderData")
	assert.True(t, providerData.Config.ControllerMode)
	assert.NotNil(t, providerData.Client)
}

func TestProviderConfigureLazyAPIDoesNotConnect(t *testing.T) {
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	confResp := configureProviderWithModel(t, jujuProvider, jujuProviderModel{
		LazyAPICheck:        types.BoolValue(true),
		ControllerAddrs:     types.StringValue("bogus-controller:17070"),
		UserName:            types.StringValue("bogus-user"),
		Password:            types.StringValue("bogus-password"),
		OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
		DefaultTimeouts:     types.ObjectNull(defaultTimeoutsObjectType.AttrTypes),
	})

	require.False(t, confResp.Diagnostics.HasError(), "unexpected configure error: %v", confResp.Diagnostics.Errors())
	providerData, ok := confResp.ResourceData.(juju.ProviderData)
	require.True(t, ok)
	require.NotNil(t, providerData.Client)
	assert.True(t, providerData.Client.IsLazyInstantiated)
}

func TestProviderConfigureDefaultDeleteTimeout(t *testing.T) {
	tests := []struct {
		name     string
		provider provider.Provider
		timeouts types.Object
		want     time.Duration
	}{
		{
			name:     "production default is unchanged",
			provider: NewJujuProvider("dev", ProviderConfiguration{}),
			timeouts: types.ObjectNull(defaultTimeoutsObjectType.AttrTypes),
		},
		{
			name:     "acceptance provider uses five minutes",
			provider: Provider,
			timeouts: types.ObjectNull(defaultTimeoutsObjectType.AttrTypes),
			want:     5 * time.Minute,
		},
		{
			name:     "empty timeout block uses five minutes",
			provider: Provider,
			timeouts: mustDefaultTimeoutsObject(t, defaultTimeoutsModel{}),
			want:     5 * time.Minute,
		},
		{
			name:     "explicit delete timeout takes precedence",
			provider: Provider,
			timeouts: mustDefaultTimeoutsObject(t, defaultTimeoutsModel{
				Delete: types.StringValue("10m"),
			}),
			want: 10 * time.Minute,
		},
		{
			name:     "explicit zero delete timeout takes precedence",
			provider: Provider,
			timeouts: mustDefaultTimeoutsObject(t, defaultTimeoutsModel{
				Delete: types.StringValue("0s"),
			}),
		},
		{
			name:     "other timeouts do not suppress delete default",
			provider: Provider,
			timeouts: mustDefaultTimeoutsObject(t, defaultTimeoutsModel{
				Create: types.StringValue("45m"),
				Update: types.StringValue("20m"),
				Read:   types.StringValue("2m"),
			}),
			want: 5 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := configureProviderWithModel(t, tt.provider, jujuProviderModel{
				LazyAPICheck:        types.BoolValue(true),
				ControllerAddrs:     types.StringValue("bogus-controller:17070"),
				UserName:            types.StringValue("bogus-user"),
				Password:            types.StringValue("bogus-password"),
				OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
				DefaultTimeouts:     tt.timeouts,
			})
			require.False(t, resp.Diagnostics.HasError(), "unexpected configure error: %v", resp.Diagnostics.Errors())
			for _, data := range []any{resp.ResourceData, resp.DataSourceData, resp.ActionData} {
				providerData, ok := data.(juju.ProviderData)
				require.True(t, ok)
				assert.Equal(t, tt.want, providerData.Config.DefaultDeleteTimeout)
				timeouts, diags := parseDefaultTimeouts(tt.timeouts)
				require.False(t, diags.HasError())
				assert.Equal(t, timeouts.create, providerData.Config.DefaultCreateTimeout)
				assert.Equal(t, timeouts.update, providerData.Config.DefaultUpdateTimeout)
				assert.Equal(t, timeouts.read, providerData.Config.DefaultReadTimeout)
			}
		})
	}
}

func TestAccLazyAPIAllowsJAASResourceValidation(t *testing.T) {
	SkipJAAS(t)

	// Force the provider onto the username/password path. Ambient JAAS
	// credentials would change the provider's authentication mode.
	t.Setenv(JujuClientIDEnvKey, "")
	t.Setenv(JujuClientSecretEnvKey, "")

	// Avoid running in parallel, SetEnv may interfere with other tests.
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: frameworkProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: `
provider "juju" {
  controller_addresses = "127.0.0.1:1"
  username             = "bogus-user"
  password             = "bogus-password"
  lazy_api_check             = true
}

resource "juju_jaas_group" "test" {
  name = "lazy-api-validation-test"
}
`,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func newConfigureRequest(t *testing.T, conf jujuProviderModel) provider.ConfigureRequest {
	schemaResp := provider.SchemaResponse{}
	Provider.Schema(context.Background(), provider.SchemaRequest{}, &schemaResp)
	assert.Equal(t, schemaResp.Diagnostics.HasError(), false)

	mapTypes := map[string]attr.Type{
		ControllerMode:          types.BoolType,
		LazyAPICheck:            types.BoolType,
		JujuController:          types.StringType,
		JujuUsername:            types.StringType,
		JujuPassword:            types.StringType,
		JujuCACert:              types.StringType,
		JujuClientID:            types.StringType,
		JujuClientSecret:        types.StringType,
		SkipFailedDeletion:      types.BoolType,
		JujuOfferingControllers: offeringControllersMapType,
		DefaultTimeouts:         defaultTimeoutsObjectType,
	}

	val, confObjErr := types.ObjectValueFrom(context.Background(), mapTypes, conf)
	assert.Equalf(t, confObjErr.HasError(), false, "failed to create config object: %v", confObjErr)

	tfval, tfValErr := val.ToTerraformValue(context.Background())
	assert.Equal(t, tfValErr, nil)

	c := tfsdk.Config{Schema: schemaResp.Schema, Raw: tfval}
	return provider.ConfigureRequest{Config: c}
}

func TestFrameworkProviderSchema(t *testing.T) {
	testAccPreCheck(t)
	jujuProvider := NewJujuProvider("dev", ProviderConfiguration{})
	req := provider.SchemaRequest{}
	resp := provider.SchemaResponse{}
	jujuProvider.Schema(context.Background(), req, &resp)
	assert.Equal(t, resp.Diagnostics.HasError(), false)
	assert.Len(t, resp.Schema.Attributes, 10)
}

func createOfferingControllerMap(t *testing.T, extControllers map[string]map[string]attr.Value) types.Map {
	controllerObjects := make(map[string]attr.Value)
	for controllerName, controllerData := range extControllers {
		// Create the offering controller object
		offeringControllerObj, objDiags := types.ObjectValue(
			offeringControllersMapElemsType,
			controllerData,
		)
		if objDiags.HasError() {
			t.Fatalf("failed to create offering controller object for controller %s: %v", controllerName, objDiags)
			return types.MapNull(offeringControllersMapType.ElemType)
		}

		controllerObjects[controllerName] = offeringControllerObj
	}

	// Create the map with all controllers
	offeringControllersMap, mapDiags := types.MapValue(
		offeringControllersMapType.ElemType,
		controllerObjects,
	)
	if mapDiags.HasError() {
		t.Fatalf("failed to create offering controllers map: %v", mapDiags)
		return types.MapNull(offeringControllersMapType.ElemType)
	}

	return offeringControllersMap
}

// TestGetJujuProviderModel tests the getJujuProviderModel function.
// Note that getJujuProviderModel falls back to "live discovery" if
// required configuration are missing. This means that testing for
// missing required fields may/may not work depending on the
// environment the tests are run in.
func TestGetJujuProviderModel(t *testing.T) {
	// Skip this test when running under JAAS
	// as the JAAS provided env vars interfere.
	SkipJAAS(t)
	tests := []struct {
		name           string
		plan           jujuProviderModel
		requireDetails bool
		setEnv         func(t *testing.T)
		wantErr        bool
		wantErrSummary string
		wantValues     jujuProviderModel
	}{
		{
			name: "ValidPlanData",
			plan: jujuProviderModel{
				ControllerAddrs:    types.StringValue("localhost:17070"),
				UserName:           types.StringValue("user"),
				Password:           types.StringValue("pass"),
				ClientID:           types.StringUnknown(),
				ClientSecret:       types.StringUnknown(),
				CACert:             types.StringValue("cert"),
				SkipFailedDeletion: types.BoolValue(true),
				OfferingControllers: createOfferingControllerMap(t, map[string]map[string]attr.Value{
					"ext-controller-1": {
						JujuController:   types.StringValue("ext-localhost:17070"),
						JujuUsername:     types.StringValue("ext-user"),
						JujuPassword:     types.StringValue("ext-pass"),
						JujuCACert:       types.StringValue("ext-cert"),
						JujuClientID:     types.StringUnknown(),
						JujuClientSecret: types.StringUnknown(),
					},
				}),
			},
			wantErr: false,
			wantValues: jujuProviderModel{
				ControllerAddrs:    types.StringValue("localhost:17070"),
				UserName:           types.StringValue("user"),
				Password:           types.StringValue("pass"),
				CACert:             types.StringValue("cert"),
				SkipFailedDeletion: types.BoolValue(true),
				OfferingControllers: createOfferingControllerMap(t, map[string]map[string]attr.Value{
					"ext-controller-1": {
						JujuController:   types.StringValue("ext-localhost:17070"),
						JujuUsername:     types.StringValue("ext-user"),
						JujuPassword:     types.StringValue("ext-pass"),
						JujuCACert:       types.StringValue("ext-cert"),
						JujuClientID:     types.StringUnknown(),
						JujuClientSecret: types.StringUnknown(),
					},
				}),
			},
		},
		{
			name: "BothLoginMethodsSet",
			plan: jujuProviderModel{
				ControllerAddrs:     types.StringValue("localhost:17070"),
				UserName:            types.StringValue("user"),
				Password:            types.StringValue("pass"),
				ClientID:            types.StringValue("client-id"),
				ClientSecret:        types.StringValue("client-secret"),
				OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
			},
			wantErr:        true,
			wantErrSummary: "Only username and password OR client id and client secret may be used.",
		},
		{
			name:           "RequireDetailsTrueWithMissingDetails",
			requireDetails: true,
			plan: jujuProviderModel{
				OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
			},
			setEnv: func(t *testing.T) {
				t.Setenv(JujuControllerEnvKey, "")
				t.Setenv(JujuUsernameEnvKey, "")
				t.Setenv(JujuPasswordEnvKey, "")
				t.Setenv(JujuCACertEnvKey, "")
				t.Setenv(JujuClientIDEnvKey, "")
				t.Setenv(JujuClientSecretEnvKey, "")
				t.Setenv("PATH", "")
			},
			wantErr:        true,
			wantErrSummary: "Username and password or client id and client secret must be set",
		},
		{
			name:           "RequireDetailsFalseWithoutMissingDetails",
			requireDetails: false,
			plan: jujuProviderModel{
				SkipFailedDeletion:  types.BoolValue(true),
				OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
			},
			setEnv: func(t *testing.T) {
				t.Setenv(JujuControllerEnvKey, "")
				t.Setenv(JujuUsernameEnvKey, "")
				t.Setenv(JujuPasswordEnvKey, "")
				t.Setenv(JujuCACertEnvKey, "")
				t.Setenv(JujuClientIDEnvKey, "")
				t.Setenv(JujuClientSecretEnvKey, "")
				t.Setenv("PATH", "")
			},
			wantErr: false,
			wantValues: jujuProviderModel{
				SkipFailedDeletion:  types.BoolValue(true),
				OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
			},
		},
		{
			name: "EnvVarsUsed",
			plan: jujuProviderModel{
				OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
			},
			setEnv: func(t *testing.T) {
				t.Setenv(JujuControllerEnvKey, "env-controller:17070")
				t.Setenv(JujuUsernameEnvKey, "env-user")
				t.Setenv(JujuPasswordEnvKey, "env-pass")
				t.Setenv(JujuCACertEnvKey, "env-cert")
				t.Setenv(SkipFailedDeletionEnvKey, "false")
			},
			wantErr: false,
			wantValues: jujuProviderModel{
				ControllerAddrs:     types.StringValue("env-controller:17070"),
				UserName:            types.StringValue("env-user"),
				Password:            types.StringValue("env-pass"),
				CACert:              types.StringValue("env-cert"),
				SkipFailedDeletion:  types.BoolValue(false),
				OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
			},
		},
		{
			name: "MixPlanAndEnvVars",
			plan: jujuProviderModel{
				ControllerAddrs:     types.StringValue("localhost:17070"),
				UserName:            types.StringValue("user"),
				CACert:              types.StringValue("cert"),
				OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
			},
			setEnv: func(t *testing.T) {
				t.Setenv(JujuPasswordEnvKey, "env-pass")
				t.Setenv(SkipFailedDeletionEnvKey, "true")
			},
			wantErr: false,
			wantValues: jujuProviderModel{
				ControllerAddrs:     types.StringValue("localhost:17070"),
				UserName:            types.StringValue("user"),
				Password:            types.StringValue("env-pass"),
				CACert:              types.StringValue("cert"),
				SkipFailedDeletion:  types.BoolValue(true),
				OfferingControllers: types.MapNull(offeringControllersMapType.ElemType),
			},
		},
		{
			name: "ConfigOverridesEnvVars",
			plan: jujuProviderModel{
				ControllerAddrs:    types.StringValue("localhost:17070"),
				UserName:           types.StringValue("user"),
				Password:           types.StringValue("pass"),
				CACert:             types.StringValue("cert"),
				SkipFailedDeletion: types.BoolValue(false),
				OfferingControllers: createOfferingControllerMap(t, map[string]map[string]attr.Value{
					"ext-controller-4": {
						JujuController:   types.StringValue("ext-localhost:17070"),
						JujuUsername:     types.StringValue("ext-user"),
						JujuPassword:     types.StringValue("ext-pass"),
						JujuCACert:       types.StringValue("ext-cert"),
						JujuClientID:     types.StringUnknown(),
						JujuClientSecret: types.StringUnknown(),
					},
				}),
			},
			setEnv: func(t *testing.T) {
				t.Setenv(JujuUsernameEnvKey, "env-user")
				t.Setenv(JujuPasswordEnvKey, "env-pass")
			},
			wantErr: false,
			wantValues: jujuProviderModel{
				ControllerAddrs:    types.StringValue("localhost:17070"),
				UserName:           types.StringValue("user"),
				Password:           types.StringValue("pass"),
				CACert:             types.StringValue("cert"),
				SkipFailedDeletion: types.BoolValue(false),
				OfferingControllers: createOfferingControllerMap(t, map[string]map[string]attr.Value{
					"ext-controller-4": {
						JujuController:   types.StringValue("ext-localhost:17070"),
						JujuUsername:     types.StringValue("ext-user"),
						JujuPassword:     types.StringValue("ext-pass"),
						JujuCACert:       types.StringValue("ext-cert"),
						JujuClientID:     types.StringUnknown(),
						JujuClientSecret: types.StringUnknown(),
					},
				}),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setEnv != nil {
				tt.setEnv(t)
			}

			model, diags := getJujuProviderModel(context.Background(), tt.plan, tt.requireDetails)

			if tt.wantErrSummary != "" {
				require.True(t, diags.HasError())
				found := false
				for _, err := range diags.Errors() {
					if err.Summary() == tt.wantErrSummary {
						found = true
						break
					}
				}
				assert.True(t, found, "Expected error for %s", tt.name)
			} else {
				require.False(t, diags.HasError(), "Unexpected error :%v", diags.Errors())
				assert.Equal(t, tt.wantValues, model)
			}
		})
	}
}

func expectedResourceOwner() string {
	// Only 1 field is expected to be populated.
	username := os.Getenv(JujuUsernameEnvKey)
	clientId := os.Getenv(JujuClientIDEnvKey)
	if clientId != "" {
		clientId = clientId + "@serviceaccount"
	}
	return username + clientId
}

func TestAcc_ProviderControllerModeError(t *testing.T) {
	// This test needs a local provider factory because changing the provider.controller_mode
	// flag was persisted between tests when using the global frameworkProviderFactories.
	localProviderFactory := map[string]func() (tfprotov6.ProviderServer, error){
		"juju": providerserver.NewProtocol6WithError(NewJujuProvider("dev", ProviderConfiguration{})),
	}
	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: localProviderFactory,
		Steps: []resource.TestStep{
			{
				Config:      testAccProviderControllerResourceModeErrorResource(true),
				ExpectError: regexp.MustCompile(`.*when controller_mode is true.*`),
			},
			{
				Config:      testAccProviderControllerResourceModeErrorResource(false),
				ExpectError: regexp.MustCompile(`.*when controller_mode is false.*`),
			},
			{
				Config:      testAccProviderControllerResourceModeErrorDataSource(),
				ExpectError: regexp.MustCompile(`.*when controller_mode is true.*`),
			},
		},
	})
}

func testAccProviderControllerResourceModeErrorResource(controllerMode bool) string {
	if controllerMode {
		return `
provider "juju" {
  controller_mode = true
}

resource "juju_model" "test_model" {
  name = "test-model-bootstrap-only"
}
`
	} else {
		return `
provider "juju" {
  controller_mode = false
}

resource "juju_controller" "controller" {
  name          = "a"

  juju_binary     = "binary"

  cloud = {
    name   = "a"
	auth_types = ["certificate"]
	type = "kubernetes"
	endpoint = ""
	ca_certificates = [""]
	config = {}
	host_cloud_region = ""
  } 

  cloud_credential = {
	name = "a"
	auth_type = "clientcertificate"
	
	attributes = {}
  }
}
`
	}
}

func testAccProviderControllerResourceModeErrorDataSource() string {
	return `
provider "juju" {
  controller_mode = true
}

data "juju_model" "test_model" {
  name = "test-model-bootstrap-only"
  owner = "some-owner"
}
`
}

func TestParseDefaultTimeouts(t *testing.T) {
	tests := []struct {
		name    string
		obj     types.Object
		want    defaultTimeouts
		wantErr bool
	}{
		{
			name: "null object leaves zero durations",
			obj:  types.ObjectNull(defaultTimeoutsObjectType.AttrTypes),
			want: defaultTimeouts{},
		},
		{
			name: "all unset leaves zero durations",
			obj: mustDefaultTimeoutsObject(t, defaultTimeoutsModel{
				Create: types.StringNull(),
				Update: types.StringNull(),
				Delete: types.StringNull(),
				Read:   types.StringNull(),
			}),
			want: defaultTimeouts{},
		},
		{
			name: "valid durations parse",
			obj: mustDefaultTimeoutsObject(t, defaultTimeoutsModel{
				Create: types.StringValue("60m"),
				Update: types.StringValue("2h"),
				Delete: types.StringValue("15m"),
				Read:   types.StringValue("5m"),
			}),
			want: defaultTimeouts{
				create: 60 * time.Minute,
				update: 2 * time.Hour,
				delete: 15 * time.Minute,
				read:   5 * time.Minute,
			},
		},
		{
			name: "invalid duration reports error",
			obj: mustDefaultTimeoutsObject(t, defaultTimeoutsModel{
				Create: types.StringValue("not-a-duration"),
			}),
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, diags := parseDefaultTimeouts(tc.obj)
			if tc.wantErr {
				if !diags.HasError() {
					t.Fatalf("expected an error diagnostic, got none")
				}
				return
			}
			if diags.HasError() {
				t.Fatalf("unexpected error diagnostics: %v", diags)
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// mustDefaultTimeoutsObject builds a types.Object from a defaultTimeoutsModel,
// failing the test if conversion reports diagnostics.
func mustDefaultTimeoutsObject(t *testing.T, model defaultTimeoutsModel) types.Object {
	obj, diags := types.ObjectValueFrom(context.Background(), defaultTimeoutsObjectType.AttrTypes, model)
	if diags.HasError() {
		t.Fatalf("failed to build default_timeouts object: %v", diags)
	}
	return obj
}
