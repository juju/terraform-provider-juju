// Copyright 2026 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package provider

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/canonical/jimm-go-sdk/v4/api/params"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/stretchr/testify/require"
)

// fakeControllerLister records the calls made to it and returns canned
// results.
type fakeControllerLister struct {
	controllers []params.ControllerInfo
	err         error

	calls      int
	gotCloud   string
	gotRegion  string
	gotVersion string
	gotOrderBy string
}

func (f *fakeControllerLister) ListAvailableControllers(_ context.Context, cloud, region, version, orderBy string) ([]params.ControllerInfo, error) {
	f.calls++
	f.gotCloud, f.gotRegion, f.gotVersion, f.gotOrderBy = cloud, region, version, orderBy
	return f.controllers, f.err
}

type modelPlacementController struct {
	Name    string `tfsdk:"name"`
	Version string `tfsdk:"version"`
}

func modelPlacementSchema(t *testing.T) schema.Schema {
	t.Helper()
	var resp resource.SchemaResponse
	NewJAASModelPlacementResource().Schema(t.Context(), resource.SchemaRequest{}, &resp)
	require.False(t, resp.Diagnostics.HasError(), "%v", resp.Diagnostics)
	return resp.Schema
}

func nullModelPlacementRaw(ctx context.Context, s schema.Schema) tftypes.Value {
	return tftypes.NewValue(s.Type().TerraformType(ctx), nil)
}

// plannedModelPlacement returns a plan as the framework would build it for
// a create, with the computed attributes unknown.
func plannedModelPlacement(t *testing.T, s schema.Schema, cloud, region, version, orderBy string) tfsdk.Plan {
	t.Helper()
	plan := tfsdk.Plan{Schema: s, Raw: nullModelPlacementRaw(t.Context(), s)}
	diags := plan.Set(t.Context(), jaasModelPlacementResourceModel{
		Cloud:             types.StringValue(cloud),
		Region:            types.StringValue(region),
		Version:           types.StringValue(version),
		OrderBy:           types.StringValue(orderBy),
		Controllers:       types.ListUnknown(types.ObjectType{AttrTypes: modelPlacementControllerAttrTypes}),
		ControllerName:    types.StringUnknown(),
		ControllerVersion: types.StringUnknown(),
	})
	require.False(t, diags.HasError(), "%v", diags)
	return plan
}

func createModelPlacement(t *testing.T, lister availableControllerLister, plan tfsdk.Plan) resource.CreateResponse {
	t.Helper()
	r := &jaasModelPlacementResource{lister: lister, subCtx: t.Context()}
	s := modelPlacementSchema(t)
	resp := resource.CreateResponse{
		State: tfsdk.State{Schema: s, Raw: nullModelPlacementRaw(t.Context(), s)},
	}
	r.Create(t.Context(), resource.CreateRequest{Plan: plan}, &resp)
	return resp
}

func TestJAASModelPlacementCreate(t *testing.T) {
	s := modelPlacementSchema(t)
	lister := &fakeControllerLister{
		controllers: []params.ControllerInfo{
			{Name: "env-3", AgentVersion: "4.1.3"},
			{Name: "env", AgentVersion: "4.1-beta3.1"},
			{Name: "env-2", AgentVersion: "4.0.12"},
		},
	}

	resp := createModelPlacement(t, lister, plannedModelPlacement(t, s, "aws", "eu-west-1", "4", defaultModelPlacementOrderBy))
	require.False(t, resp.Diagnostics.HasError(), "%v", resp.Diagnostics)

	require.Equal(t, 1, lister.calls)
	require.Equal(t, "aws", lister.gotCloud)
	require.Equal(t, "eu-west-1", lister.gotRegion)
	require.Equal(t, "4", lister.gotVersion)
	require.Equal(t, defaultModelPlacementOrderBy, lister.gotOrderBy)

	var got jaasModelPlacementResourceModel
	require.False(t, resp.State.Get(t.Context(), &got).HasError())
	require.Equal(t, "env-3", got.ControllerName.ValueString())
	require.Equal(t, "4.1", got.ControllerVersion.ValueString())
	require.Equal(t, defaultModelPlacementOrderBy, got.OrderBy.ValueString())

	var controllers []modelPlacementController
	require.False(t, got.Controllers.ElementsAs(t.Context(), &controllers, false).HasError())
	// The order JIMM returned is kept, and the versions are major.minor.
	require.Equal(t, []modelPlacementController{
		{Name: "env-3", Version: "4.1"},
		{Name: "env", Version: "4.1"},
		{Name: "env-2", Version: "4.0"},
	}, controllers)
}

func TestJAASModelPlacementCreateSendsOrderBy(t *testing.T) {
	s := modelPlacementSchema(t)
	lister := &fakeControllerLister{
		controllers: []params.ControllerInfo{{Name: "env", AgentVersion: "3.6.20"}},
	}

	resp := createModelPlacement(t, lister, plannedModelPlacement(t, s, "aws", "eu-west-1", "3.6", "name:asc"))
	require.False(t, resp.Diagnostics.HasError(), "%v", resp.Diagnostics)
	require.Equal(t, "name:asc", lister.gotOrderBy)
	require.Equal(t, "3.6", lister.gotVersion)
}

func TestJAASModelPlacementCreateErrors(t *testing.T) {
	tests := []struct {
		name        string
		lister      *fakeControllerLister
		wantSummary string
	}{{
		name:        "no matching controller",
		lister:      &fakeControllerLister{},
		wantSummary: "No Matching Controller",
	}, {
		name:        "list error",
		lister:      &fakeControllerLister{err: errors.New("JAAS does not support listing available controllers")},
		wantSummary: "Client Error",
	}, {
		name: "unparseable controller version",
		lister: &fakeControllerLister{
			controllers: []params.ControllerInfo{{Name: "env", AgentVersion: "bogus"}},
		},
		wantSummary: "Client Error",
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := modelPlacementSchema(t)
			resp := createModelPlacement(t, test.lister, plannedModelPlacement(t, s, "aws", "eu-west-1", "4", defaultModelPlacementOrderBy))

			require.True(t, resp.Diagnostics.HasError())
			require.Equal(t, test.wantSummary, resp.Diagnostics.Errors()[0].Summary())
			// Nothing is written to state when the create fails.
			require.True(t, resp.State.Raw.IsNull())
		})
	}
}

func TestJAASModelPlacementCreateClientNotConfigured(t *testing.T) {
	s := modelPlacementSchema(t)
	r := &jaasModelPlacementResource{}
	resp := resource.CreateResponse{State: tfsdk.State{Schema: s, Raw: nullModelPlacementRaw(t.Context(), s)}}

	r.Create(t.Context(), resource.CreateRequest{Plan: plannedModelPlacement(t, s, "aws", "eu-west-1", "4", defaultModelPlacementOrderBy)}, &resp)

	require.True(t, resp.Diagnostics.HasError())
	require.Equal(t, "Provider Error, Client Not Configured", resp.Diagnostics.Errors()[0].Summary())
}

// TestJAASModelPlacementReadMakesNoCalls checks that Read keeps the stored
// state without asking JAAS. This is what stops a change to the controllers
// in JAAS from showing up as drift.
func TestJAASModelPlacementReadMakesNoCalls(t *testing.T) {
	s := modelPlacementSchema(t)
	created := &fakeControllerLister{
		controllers: []params.ControllerInfo{{Name: "env", AgentVersion: "4.1.3"}},
	}
	createResp := createModelPlacement(t, created, plannedModelPlacement(t, s, "aws", "eu-west-1", "4", defaultModelPlacementOrderBy))
	require.False(t, createResp.Diagnostics.HasError(), "%v", createResp.Diagnostics)

	// A lister that would return a different controller if it were called.
	lister := &fakeControllerLister{
		controllers: []params.ControllerInfo{{Name: "newer", AgentVersion: "4.2.0"}},
	}
	r := &jaasModelPlacementResource{lister: lister, subCtx: t.Context()}
	resp := resource.ReadResponse{State: createResp.State}
	r.Read(t.Context(), resource.ReadRequest{State: createResp.State}, &resp)

	require.False(t, resp.Diagnostics.HasError(), "%v", resp.Diagnostics)
	require.Equal(t, 0, lister.calls)
	require.True(t, resp.State.Raw.Equal(createResp.State.Raw))
}

func TestJAASModelPlacementImportNotSupported(t *testing.T) {
	r := &jaasModelPlacementResource{}
	var resp resource.ImportStateResponse
	r.ImportState(t.Context(), resource.ImportStateRequest{ID: "anything"}, &resp)

	require.True(t, resp.Diagnostics.HasError())
	require.Equal(t, "Import Not Supported", resp.Diagnostics.Errors()[0].Summary())
}

func TestJAASModelPlacementValidators(t *testing.T) {
	s := modelPlacementSchema(t)

	tests := []struct {
		attribute string
		value     string
		wantError bool
	}{
		{attribute: "version", value: "4"},
		{attribute: "version", value: "4.1"},
		{attribute: "version", value: "36"},
		{attribute: "version", value: "4.1.3", wantError: true},
		{attribute: "version", value: "v4", wantError: true},
		{attribute: "version", value: "4.", wantError: true},
		{attribute: "version", value: "", wantError: true},
		{attribute: "version", value: "4.1-beta3", wantError: true},
		{attribute: "order_by", value: defaultModelPlacementOrderBy},
		{attribute: "order_by", value: "name:asc"},
		{attribute: "order_by", value: "name", wantError: true},
		{attribute: "order_by", value: "name:up", wantError: true},
		{attribute: "order_by", value: "name:asc,", wantError: true},
		{attribute: "order_by", value: "name:asc, version:desc", wantError: true},
		{attribute: "order_by", value: "", wantError: true},
	}

	for _, test := range tests {
		t.Run(test.attribute+"="+test.value, func(t *testing.T) {
			attribute, ok := s.Attributes[test.attribute].(schema.StringAttribute)
			require.True(t, ok)

			var resp validator.StringResponse
			for _, v := range attribute.Validators {
				v.ValidateString(t.Context(), validator.StringRequest{
					Path:        path.Root(test.attribute),
					ConfigValue: types.StringValue(test.value),
				}, &resp)
			}
			require.Equal(t, test.wantError, resp.Diagnostics.HasError(), "%v", resp.Diagnostics)
		})
	}
}

// TestJAASModelPlacementSchemaAttributes checks that the state holds only
// the arguments and the selection: no patch versions, statuses or
// addresses that would change as the controllers change.
func TestJAASModelPlacementSchemaAttributes(t *testing.T) {
	s := modelPlacementSchema(t)

	var names []string
	for name := range s.Attributes {
		names = append(names, name)
	}
	sort.Strings(names)
	require.Equal(t, []string{
		"cloud", "controller_name", "controller_version", "controllers", "order_by", "region", "version",
	}, names)

	controllers, ok := s.Attributes["controllers"].(schema.ListNestedAttribute)
	require.True(t, ok)
	var controllerNames []string
	for name := range controllers.NestedObject.Attributes {
		controllerNames = append(controllerNames, name)
	}
	sort.Strings(controllerNames)
	require.Equal(t, []string{"name", "version"}, controllerNames)

	for _, name := range []string{"cloud", "region", "version", "order_by"} {
		attribute, ok := s.Attributes[name].(schema.StringAttribute)
		require.True(t, ok)
		require.NotEmpty(t, attribute.PlanModifiers, "%s must require replacement", name)
	}
}

func TestControllerMajorMinor(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "4.1.3", want: "4.1"},
		{in: "3.6.20", want: "3.6"},
		{in: "4.1-beta3.1", want: "4.1"},
		{in: "4.0.0.1", want: "4.0"},
		{in: "", wantErr: true},
		{in: "4", wantErr: true},
		{in: "bogus", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.in, func(t *testing.T) {
			got, err := controllerMajorMinor(test.in)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}
