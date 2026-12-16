// Copyright 2026 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package provider

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/juju/version/v2"

	internaltesting "github.com/juju/terraform-provider-juju/internal/testing"
)

func TestAcc_ResourceJaasModelPlacement(t *testing.T) {
	OnlyTestAgainstJAAS(t)
	testAccPreCheck(t)

	cloud, region, controllerVersion := modelPlacementTestTarget(t)
	major := fmt.Sprintf("%d", controllerVersion.Major)
	majorMinor := fmt.Sprintf("%d.%d", controllerVersion.Major, controllerVersion.Minor)
	// No controller in JAAS has the next major version.
	nextMajor := fmt.Sprintf("%d", controllerVersion.Major+1)

	modelName := acctest.RandomWithPrefix("tf-test-placement")
	placement := "juju_jaas_model_placement.test"
	model := "juju_model.test"

	resource.ParallelTest(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: frameworkProviderFactories,
		Steps: []resource.TestStep{
			{
				// The version reaches JAAS, so a version no controller has
				// matches nothing.
				Config:      testAccResourceJaasModelPlacement(modelName, cloud, region, nextMajor),
				ExpectError: regexp.MustCompile(`No Matching Controller`),
			},
			{
				Config: testAccResourceJaasModelPlacement(modelName, cloud, region, major),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(placement, "cloud", cloud),
					resource.TestCheckResourceAttr(placement, "region", region),
					resource.TestCheckResourceAttr(placement, "version", major),
					resource.TestCheckResourceAttr(placement, "order_by", defaultModelPlacementOrderBy),
					resource.TestMatchResourceAttr(placement, "controller_version",
						regexp.MustCompile(`^`+major+`\.\d+$`)),
					resource.TestCheckResourceAttrSet(placement, "controller_name"),
					resource.TestCheckResourceAttrPair(placement, "controllers.0.name", placement, "controller_name"),
					resource.TestCheckResourceAttrPair(placement, "controllers.0.version", placement, "controller_version"),
					resource.TestCheckResourceAttrPair(model, "target_controller", placement, "controller_name"),
				),
			},
			{
				// The selection is kept in state, so a second plan is empty.
				Config:   testAccResourceJaasModelPlacement(modelName, cloud, region, major),
				PlanOnly: true,
			},
			{
				Config: testAccResourceJaasModelPlacement(modelName, cloud, region, majorMinor),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(placement, plancheck.ResourceActionReplace),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(placement, "version", majorMinor),
					resource.TestCheckResourceAttr(placement, "controller_version", majorMinor),
					resource.TestCheckResourceAttrPair(model, "target_controller", placement, "controller_name"),
				),
			},
		},
	})
}

// modelPlacementTestRegion is the region of the clouds the tests run
// against. Juju names the region of both the LXD and MicroK8s clouds
// localhost.
const modelPlacementTestRegion = "localhost"

// modelPlacementTestTarget returns the cloud, region and version of the
// controller a placement for the test cloud would select. It asks JAAS the
// same way the resource does, and skips the test when JAAS can't list
// available controllers.
func modelPlacementTestTarget(t *testing.T) (string, string, version.Number) {
	t.Helper()

	cloud := testingCloud.CloudName()
	region := modelPlacementTestRegion
	controllers, err := TestClient.Jaas.ListAvailableControllers(t.Context(), cloud, region, "", defaultModelPlacementOrderBy)
	if err != nil && strings.Contains(err.Error(), "JIMM facade version 5") {
		t.Skipf("skipping, JAAS does not support listing available controllers: %v", err)
	}
	if err != nil {
		t.Fatalf("unable to list available controllers from JAAS: %v", err)
	}
	if len(controllers) == 0 {
		t.Fatalf("no available controller in JAAS serves cloud %q region %q, or the test user "+
			"has no add-model access to one", cloud, region)
	}

	v, err := version.Parse(controllers[0].AgentVersion)
	if err != nil {
		t.Fatalf("unable to parse version %q of controller %q: %v",
			controllers[0].AgentVersion, controllers[0].Name, err)
	}
	return cloud, region, v
}

// testJAASModelPlacementSteps returns steps that check placements when JAAS
// has two controllers. They run after testJAASControllerResourceSteps, which
// registers controllerName with JAAS next to the controller JAAS already
// has, so only tests that bootstrap a controller use them.
//
// No model is placed on controllerName, so it can still be unregistered
// without force.
func testJAASModelPlacementSteps(t *testing.T, controllerName, agentVersion string, bootstrapConfig map[string]string) []resource.TestStep {
	major := fmt.Sprintf("%d", version.MustParse(agentVersion).Major)
	newest := "juju_jaas_model_placement.newest"
	oldest := "juju_jaas_model_placement.oldest"
	skip := skipUnlessModelPlacementSupported(t)

	return []resource.TestStep{{
		// controllerName is the newest controller in JAAS, so the order
		// decides which of the two controllers is picked.
		SkipFunc: skip,
		Config: testAccResourceControllerAndJAASRegistration(controllerName, agentVersion, bootstrapConfig, nil, nil) +
			testAccJaasModelPlacementsAcrossControllers(major, true),
		Check: resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(newest, "controller_name", controllerName),
			resource.TestCheckResourceAttrWith(oldest, "controller_name", func(name string) error {
				if name == controllerName {
					return fmt.Errorf("expected the oldest controller, got the newest %q", name)
				}
				return nil
			}),
			resource.TestCheckResourceAttrWith(newest, "controllers.#", func(count string) error {
				n, err := strconv.Atoi(count)
				if err != nil {
					return err
				}
				if n < 2 {
					return fmt.Errorf("expected at least 2 controllers, got %d", n)
				}
				return nil
			}),
		),
	}, {
		// Unregistering the controller newest picked leaves both
		// placements as they are, because the pick is only made on create.
		SkipFunc: skip,
		Config: testAccResourceControllerWithJujuBinary(controllerName, agentVersion, bootstrapConfig, nil, nil) +
			testAccJaasModelPlacementsAcrossControllers(major, false),
		ConfigPlanChecks: resource.ConfigPlanChecks{
			PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction("juju_jaas_controller.jaas", plancheck.ResourceActionDestroy),
				plancheck.ExpectResourceAction(newest, plancheck.ResourceActionNoop),
				plancheck.ExpectResourceAction(oldest, plancheck.ResourceActionNoop),
			},
		},
		Check: resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(newest, "controller_name", controllerName),
			testAccCheckJaasControllerRegistered(t, controllerName, false),
		),
	}}
}

// skipUnlessModelPlacementSupported returns a SkipFunc that skips a step
// unless the tests run against a JAAS with version 5 of the JIMM facade.
func skipUnlessModelPlacementSupported(t *testing.T) func() (bool, error) {
	return func() (bool, error) {
		if !isJAAS() {
			return true, nil
		}
		testAccPreCheck(t)
		_, err := TestClient.Jaas.ListAvailableControllers(t.Context(), testingCloud.CloudName(),
			modelPlacementTestRegion, "", defaultModelPlacementOrderBy)
		if err != nil && strings.Contains(err.Error(), "JIMM facade version 5") {
			return true, nil
		}
		return false, err
	}
}

// testAccJaasModelPlacementsAcrossControllers returns two placements for the
// test cloud, one picking the newest controller and one the oldest. The
// bootstrap tests run the provider in controller mode, which placements
// can't use, so they use a second provider configured from the environment.
func testAccJaasModelPlacementsAcrossControllers(version string, dependsOnRegistration bool) string {
	return internaltesting.GetStringFromTemplateWithData(
		"testAccJaasModelPlacementsAcrossControllers",
		`
provider "juju" {
  alias = "jaas"
}

resource "juju_jaas_model_placement" "newest" {
  provider = juju.jaas
  cloud    = "{{ .Cloud }}"
  region   = "{{ .Region }}"
  version  = "{{ .Version }}"
  order_by = "created_at:desc,name:asc"
{{- if .DependsOnRegistration }}

  depends_on = [juju_jaas_controller.jaas]
{{- end }}
}

resource "juju_jaas_model_placement" "oldest" {
  provider = juju.jaas
  cloud    = "{{ .Cloud }}"
  region   = "{{ .Region }}"
  version  = "{{ .Version }}"
  order_by = "created_at:asc,name:asc"
{{- if .DependsOnRegistration }}

  depends_on = [juju_jaas_controller.jaas]
{{- end }}
}
`, internaltesting.TemplateData{
			"Cloud":                 testingCloud.CloudName(),
			"Region":                modelPlacementTestRegion,
			"Version":               version,
			"DependsOnRegistration": dependsOnRegistration,
		})
}

func testAccResourceJaasModelPlacement(modelName, cloud, region, version string) string {
	return internaltesting.GetStringFromTemplateWithData(
		"testAccResourceJaasModelPlacement",
		`
resource "juju_jaas_model_placement" "test" {
  cloud   = "{{ .Cloud }}"
  region  = "{{ .Region }}"
  version = "{{ .Version }}"
}

resource "juju_model" "test" {
  name              = "{{ .ModelName }}"
  target_controller = juju_jaas_model_placement.test.controller_name

  cloud {
    name   = "{{ .Cloud }}"
    region = "{{ .Region }}"
  }
}
`, internaltesting.TemplateData{
			"ModelName": modelName,
			"Cloud":     cloud,
			"Region":    region,
			"Version":   version,
		})
}
