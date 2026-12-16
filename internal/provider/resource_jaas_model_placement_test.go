// Copyright 2026 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package provider

import (
	"fmt"
	"regexp"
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
				Config:      testAccResourceJaasModelPlacement(cloud, region, nextMajor, ""),
				ExpectError: regexp.MustCompile(`No Matching Controller`),
			},
			{
				// Created in the same apply, controller_name is unknown when
				// the model is planned, so this checks juju_model accepts an
				// unknown target_controller. The framework's plan after the
				// apply also checks that the selection is kept, so a second
				// plan is empty.
				Config: testAccResourceJaasModelPlacement(cloud, region, major, modelName),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(placement, "cloud", cloud),
					resource.TestCheckResourceAttr(placement, "region", region),
					resource.TestCheckResourceAttr(placement, "version", major),
					resource.TestCheckNoResourceAttr(placement, "order_by"),
					resource.TestMatchResourceAttr(placement, "controller_version",
						regexp.MustCompile(`^`+major+`\.\d+$`)),
					resource.TestCheckResourceAttrSet(placement, "controller_name"),
					resource.TestCheckResourceAttrPair(placement, "controllers.0.name", placement, "controller_name"),
					resource.TestCheckResourceAttrPair(placement, "controllers.0.version", placement, "controller_version"),
					resource.TestCheckResourceAttrPair(model, "target_controller", placement, "controller_name"),
				),
			},
			{
				// Removing the model leaves the placement as it is.
				Config: testAccResourceJaasModelPlacement(cloud, region, major, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(model, plancheck.ResourceActionDestroy),
						plancheck.ExpectResourceAction(placement, plancheck.ResourceActionNoop),
					},
				},
			},
			{
				Config: testAccResourceJaasModelPlacement(cloud, region, majorMinor, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(placement, plancheck.ResourceActionReplace),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(placement, "version", majorMinor),
					resource.TestCheckResourceAttr(placement, "controller_version", majorMinor),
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
	controllers, err := TestClient.Jaas.ListAvailableControllers(t.Context(), cloud, region, "", "")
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

// testAccResourceJaasModelPlacement returns a placement for the cloud region
// and version, and a model that uses it when modelName is set.
func testAccResourceJaasModelPlacement(cloud, region, version, modelName string) string {
	return internaltesting.GetStringFromTemplateWithData(
		"testAccResourceJaasModelPlacement",
		`
resource "juju_jaas_model_placement" "test" {
  cloud   = "{{ .Cloud }}"
  region  = "{{ .Region }}"
  version = "{{ .Version }}"
}
{{- if .ModelName }}

resource "juju_model" "test" {
  name              = "{{ .ModelName }}"
  target_controller = juju_jaas_model_placement.test.controller_name

  cloud {
    name   = juju_jaas_model_placement.test.cloud
    region = juju_jaas_model_placement.test.region
  }
}
{{- end }}
`, internaltesting.TemplateData{
			"ModelName": modelName,
			"Cloud":     cloud,
			"Region":    region,
			"Version":   version,
		})
}
