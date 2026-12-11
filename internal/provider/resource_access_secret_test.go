// Copyright 2024 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package provider

import (
	"fmt"
	"os"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	internaltesting "github.com/juju/terraform-provider-juju/internal/testing"
)

// TestAcc_ResourceAccessSecret_GrantRevoke tests the creation of a secret access resource. This is a contrived test as
// the applications used don't actually require a user secret.
// TODO(anvial): Add a test that uses a secret that is actually required by the application.
func TestAcc_ResourceAccessSecret_GrantRevoke(t *testing.T) {
	skipTestIfSecretsNotSupported(t)

	modelName := acctest.RandomWithPrefix("tf-test-model")

	resource.ParallelTest(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: frameworkProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccResourceSecretWithAccess(modelName, false, true),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPair("juju_model."+modelName, "uuid", "juju_access_secret.test_access_secret", "model_uuid"),
					resource.TestCheckResourceAttr("juju_access_secret.test_access_secret", "applications.0", "jul"),
				),
			},
			{
				Config: testAccResourceSecretWithAccess(modelName, true, true),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPair("juju_model."+modelName, "uuid", "juju_access_secret.test_access_secret", "model_uuid"),
					resource.TestCheckResourceAttr("juju_access_secret.test_access_secret", "applications.0", "jul"),
					resource.TestCheckResourceAttr("juju_access_secret.test_access_secret", "applications.1", "jul2"),
				),
			},
			{
				Config: testAccResourceSecretWithAccess(modelName, false, true),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPair("juju_model."+modelName, "uuid", "juju_access_secret.test_access_secret", "model_uuid"),
					resource.TestCheckResourceAttr("juju_access_secret.test_access_secret", "applications.0", "jul"),
				),
			},
		},
	})
}

func TestAcc_ResourceAccessSecret_Import(t *testing.T) {
	skipTestIfSecretsNotSupported(t)

	modelName := acctest.RandomWithPrefix("tf-test-model")

	resource.ParallelTest(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: frameworkProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccResourceSecretWithAccess(modelName, true, true),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPair("juju_model."+modelName, "uuid", "juju_access_secret.test_access_secret", "model_uuid"),
					resource.TestCheckResourceAttr("juju_access_secret.test_access_secret", "applications.0", "jul"),
				),
			},
			{
				ImportStateVerify: true,
				ImportState:       true,
				ResourceName:      "juju_access_secret.test_access_secret",
				ImportStateIdFunc: func(s *terraform.State) (string, error) {
					// The import ID for the secret access resource is not the same as the
					// resource ID. It is in the format modelUUID:name, where modelUUID
					// is the UUID of the model and name is the name of the secret.
					rs, ok := s.RootModule().Resources["juju_access_secret.test_access_secret"]
					if !ok {
						return "", fmt.Errorf("resource not found in state: juju_access_secret.test_access_secret")
					}
					id := rs.Primary.Attributes["model_uuid"]
					if id == "" {
						return "", fmt.Errorf("model_uuid is empty in state")
					}
					return fmt.Sprintf("%s:test_secret_name", id), nil
				},
			},
		},
	})
}

func testAccResourceSecretWithAccess(modelName string, allApplicationAccess bool, useModelUUID bool) string {
	return internaltesting.GetStringFromTemplateWithData(
		"testAccResourceSecret",
		`resource "juju_model" "{{.ModelName}}" {
  name = "{{.ModelName}}"
}

resource "juju_application" "jul" {
  name  = "jul"
  {{- if eq .UseModelUUID false }}
  model = juju_model.{{.ModelName}}.name
  {{- else }}
  model_uuid = juju_model.{{.ModelName}}.uuid
  {{- end }}

  charm {
	name     = "ubuntu-lite"
	revision = 4
	channel  = "latest/stable"
  }

  # No units needed: test only checks secret access grant by application name.
  units = 0
}

resource "juju_application" "jul2" {
  name  = "jul2"
  {{- if eq .UseModelUUID false }}
  model = juju_model.{{.ModelName}}.name
  {{- else }}
  model_uuid = juju_model.{{.ModelName}}.uuid
  {{- end }}

  charm {
	name     = "ubuntu-lite"
	revision = 4
	channel  = "latest/stable"
  }

  # No units needed: test only checks secret access grant by application name.
  units = 0
}

resource "juju_secret" "test_secret" {
  {{- if eq .UseModelUUID false }}
  model = juju_model.{{.ModelName}}.name
  {{- else }}
  model_uuid = juju_model.{{.ModelName}}.uuid
  {{- end }}
  
  name  = "test_secret_name"
  value = {
	key1 = "value1"
	key2 = "value2"
  }
  info  = "This is my secret"
}

resource "juju_access_secret" "test_access_secret" {
  {{- if eq .UseModelUUID false }}
  model = juju_model.{{.ModelName}}.name
  {{- else }}
  model_uuid = juju_model.{{.ModelName}}.uuid
  {{- end }}
  {{- if .AllApplicationAccess }}
  applications = [
    juju_application.jul.name, juju_application.jul2.name
  ]
  {{- else }}
  applications = [
    juju_application.jul.name
  ]
  {{- end }}
  secret_id = juju_secret.test_secret.secret_id
}
`, internaltesting.TemplateData{
			"ModelName":            modelName,
			"AllApplicationAccess": allApplicationAccess,
			"UseModelUUID":         useModelUUID,
		})
}

func TestAcc_ResourceAccessSecret_UpgradeV1ToV2(t *testing.T) {
	SkipAgainstJuju4(t)
	agentVersion := os.Getenv(TestJujuAgentVersion)
	if agentVersion == "" {
		t.Errorf("%s is not set", TestJujuAgentVersion)
	} else if internaltesting.CompareVersions(agentVersion, "3.3.0") < 0 {
		t.Skipf("%s is not set or is below 3.3.0", TestJujuAgentVersion)
	}

	modelName := acctest.RandomWithPrefix("tf-test-model")

	resource.ParallelTest(t, resource.TestCase{
		PreCheck: func() { testAccPreCheck(t) },

		Steps: []resource.TestStep{
			{
				ExternalProviders: map[string]resource.ExternalProvider{
					"juju": {
						// Last v0.x release: schema version 1 here.
						VersionConstraint: "0.23.3",
						Source:            "juju/juju",
					},
				},
				Config: testAccResourceSecretWithAccess(modelName, true, false),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("juju_access_secret.test_access_secret", "model", modelName),
					resource.TestCheckResourceAttr("juju_access_secret.test_access_secret", "applications.0", "jul"),
				),
			},
			{
				ProtoV6ProviderFactories: frameworkProviderFactories,
				Config:                   testAccResourceSecretWithAccess(modelName, true, true),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("juju_access_secret.test_access_secret", plancheck.ResourceActionNoop),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPair("juju_model."+modelName, "uuid", "juju_access_secret.test_access_secret", "model_uuid"),
					resource.TestCheckResourceAttr("juju_access_secret.test_access_secret", "applications.0", "jul"),
				),
			},
		},
	})
}

func TestAcc_ResourceAccessSecret_UpgradeV0ToV2(t *testing.T) {
	SkipAgainstJuju4(t)
	agentVersion := os.Getenv(TestJujuAgentVersion)
	if agentVersion == "" {
		t.Errorf("%s is not set", TestJujuAgentVersion)
	} else if internaltesting.CompareVersions(agentVersion, "3.3.0") < 0 {
		t.Skipf("%s is not set or is below 3.3.0", TestJujuAgentVersion)
	}

	modelName := acctest.RandomWithPrefix("tf-test-model")

	resource.ParallelTest(t, resource.TestCase{
		PreCheck: func() { testAccPreCheck(t) },

		Steps: []resource.TestStep{
			{
				ExternalProviders: map[string]resource.ExternalProvider{
					"juju": {
						// Schema version 0 here: `applications` is a list.
						VersionConstraint: "0.20.0",
						Source:            "juju/juju",
					},
				},
				Config: testAccResourceSecretWithAccess(modelName, true, false),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("juju_access_secret.test_access_secret", "model", modelName),
					resource.TestCheckResourceAttr("juju_access_secret.test_access_secret", "applications.0", "jul"),
				),
			},
			{
				ProtoV6ProviderFactories: frameworkProviderFactories,
				Config:                   testAccResourceSecretWithAccess(modelName, true, true),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("juju_access_secret.test_access_secret", plancheck.ResourceActionNoop),
					},
				},
			},
		},
	})
}
