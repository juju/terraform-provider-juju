// Copyright 2026 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package provider

import (
	"context"
	"fmt"
	"regexp"

	"github.com/canonical/jimm-go-sdk/v4/api/params"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/juju/version/v2"

	"github.com/juju/terraform-provider-juju/internal/juju"
)

// defaultModelPlacementOrderBy is the order used to rank the matching
// controllers when order_by is not set. It is always sent to JIMM so the
// result does not depend on JIMM's own default.
const defaultModelPlacementOrderBy = "version:desc,priority:desc,created_at:desc,name:asc"

var (
	// modelPlacementVersionRegex matches a major ("4") or major.minor
	// ("4.1") version.
	modelPlacementVersionRegex = regexp.MustCompile(`^\d+(\.\d+)?$`)

	// modelPlacementOrderByRegex matches a comma-separated list of
	// key:direction pairs. JIMM validates the keys.
	modelPlacementOrderByRegex = regexp.MustCompile(`^[a-z_]+:(asc|desc)(,[a-z_]+:(asc|desc))*$`)
)

// Ensure provider defined types fully satisfy framework interfaces.
var _ resource.Resource = &jaasModelPlacementResource{}
var _ resource.ResourceWithConfigure = &jaasModelPlacementResource{}
var _ resource.ResourceWithConfigValidators = &jaasModelPlacementResource{}
var _ resource.ResourceWithImportState = &jaasModelPlacementResource{}

// availableControllerLister lists the available JAAS controllers that match
// a cloud region and version, in the requested order.
type availableControllerLister interface {
	ListAvailableControllers(ctx context.Context, cloud, region, version, orderBy string) ([]params.ControllerInfo, error)
}

// NewJAASModelPlacementResource returns a new instance of the JAAS model
// placement resource.
func NewJAASModelPlacementResource() resource.Resource {
	return &jaasModelPlacementResource{}
}

// jaasModelPlacementResource selects a JAAS controller once, at create
// time, and keeps the result in state so that later changes to the
// controller fleet don't move models.
type jaasModelPlacementResource struct {
	client *juju.Client
	lister availableControllerLister

	// subCtx is the context created with the new tflog subsystem.
	subCtx context.Context
}

type jaasModelPlacementResourceModel struct {
	Cloud             types.String `tfsdk:"cloud"`
	Region            types.String `tfsdk:"region"`
	Version           types.String `tfsdk:"version"`
	OrderBy           types.String `tfsdk:"order_by"`
	Controllers       types.List   `tfsdk:"controllers"`
	ControllerName    types.String `tfsdk:"controller_name"`
	ControllerVersion types.String `tfsdk:"controller_version"`
}

// modelPlacementControllerAttrTypes are the attribute types of an element
// of the controllers list.
var modelPlacementControllerAttrTypes = map[string]attr.Type{
	"name":    types.StringType,
	"version": types.StringType,
}

// Metadata returns the resource type name.
func (r *jaasModelPlacementResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_jaas_model_placement"
}

// Schema defines the schema for the resource.
func (r *jaasModelPlacementResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A resource that selects a JAAS controller for a cloud region and controller version. " +
			"The selection is made once, when the resource is created, and kept in state. Later changes to " +
			"the controllers in JAAS do not change the selection. Use `controller_name` as the " +
			"`target_controller` of a `juju_model`. Changing any argument selects a controller again and " +
			"replaces this resource, which also replaces any models that use it.",
		Attributes: map[string]schema.Attribute{
			"cloud": schema.StringAttribute{
				Description: "Name of the cloud the controller must serve.",
				Required:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"region": schema.StringAttribute{
				Description: "Name of the cloud region the controller must serve.",
				Required:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"version": schema.StringAttribute{
				Description: "Controller version to match, either a major version (`4`) or a major.minor " +
					"version (`4.1`). A major version matches any minor version, and a major.minor version " +
					"matches any patch version.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.RegexMatches(
						modelPlacementVersionRegex,
						`must be a major version such as "4" or a major.minor version such as "4.1"`,
					),
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"order_by": schema.StringAttribute{
				Description: "Order used to rank the matching controllers, as a comma-separated list of " +
					"`key:direction` pairs. Keys are `version`, `priority`, `created_at` and `name`, and " +
					"directions are `asc` and `desc`. The first controller in this order is selected. " +
					"Defaults to `" + defaultModelPlacementOrderBy + "`.",
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString(defaultModelPlacementOrderBy),
				Validators: []validator.String{
					stringvalidator.RegexMatches(
						modelPlacementOrderByRegex,
						`must be a comma-separated list of key:direction pairs, for example "version:desc,name:asc"`,
					),
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"controllers": schema.ListNestedAttribute{
				Description: "The controllers that matched when the resource was created, in `order_by` " +
					"order. Versions are major.minor only.",
				Computed: true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"name": schema.StringAttribute{
							Description: "Name of the controller.",
							Computed:    true,
						},
						"version": schema.StringAttribute{
							Description: "Major.minor version of the controller.",
							Computed:    true,
						},
					},
				},
				PlanModifiers: []planmodifier.List{
					listplanmodifier.UseStateForUnknown(),
				},
			},
			"controller_name": schema.StringAttribute{
				Description: "Name of the selected controller, the first entry in `controllers`.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"controller_version": schema.StringAttribute{
				Description: "Major.minor version of the selected controller.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
		},
	}
}

// Configure sets the provider configured client to the resource.
func (r *jaasModelPlacementResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	// Prevent panic if the provider has not been configured.
	if req.ProviderData == nil {
		return
	}

	provider, diags := getProviderData(req, false)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	r.client = provider.Client
	r.lister = &provider.Client.Jaas
	r.subCtx = tflog.NewSubsystem(ctx, LogResourceJAASModelPlacement)
}

// ConfigValidators sets validators for the resource.
func (r *jaasModelPlacementResource) ConfigValidators(_ context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		NewResourceRequiresJAASValidator(r.client),
	}
}

// Create selects a controller and stores the result in state.
func (r *jaasModelPlacementResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if r.lister == nil {
		addClientNotConfiguredError(&resp.Diagnostics, LogResourceJAASModelPlacement, "create")
		return
	}

	var plan jaasModelPlacementResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	cloud := plan.Cloud.ValueString()
	region := plan.Region.ValueString()
	wantVersion := plan.Version.ValueString()
	orderBy := plan.OrderBy.ValueString()
	if orderBy == "" {
		orderBy = defaultModelPlacementOrderBy
		plan.OrderBy = types.StringValue(orderBy)
	}

	controllers, err := r.lister.ListAvailableControllers(ctx, cloud, region, wantVersion, orderBy)
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf(
			"Unable to list available controllers for cloud %q, region %q and version %q, got error: %s",
			cloud, region, wantVersion, err))
		return
	}
	// JIMM returns an empty list rather than an error when nothing matches.
	if len(controllers) == 0 {
		resp.Diagnostics.AddError("No Matching Controller", fmt.Sprintf(
			"No available JAAS controller serves cloud %q, region %q with version %q, "+
				"or you do not have add-model access to one.",
			cloud, region, wantVersion))
		return
	}

	elems := make([]attr.Value, 0, len(controllers))
	for _, c := range controllers {
		majorMinor, err := controllerMajorMinor(c.AgentVersion)
		if err != nil {
			resp.Diagnostics.AddError("Client Error", fmt.Sprintf(
				"Unable to parse version %q of controller %q, got error: %s",
				c.AgentVersion, c.Name, err))
			return
		}
		elem, diags := types.ObjectValue(modelPlacementControllerAttrTypes, map[string]attr.Value{
			"name":    types.StringValue(c.Name),
			"version": types.StringValue(majorMinor),
		})
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		elems = append(elems, elem)
	}

	list, diags := types.ListValue(types.ObjectType{AttrTypes: modelPlacementControllerAttrTypes}, elems)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	selected := elems[0].(types.Object).Attributes()
	plan.Controllers = list
	plan.ControllerName = selected["name"].(types.String)
	plan.ControllerVersion = selected["version"].(types.String)

	tflog.Debug(r.subCtx, "selected JAAS controller for model placement", map[string]any{
		"cloud":      cloud,
		"region":     region,
		"version":    wantVersion,
		"order_by":   orderBy,
		"controller": plan.ControllerName.ValueString(),
		"matches":    len(controllers),
	})

	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

// Read keeps the stored state. It makes no call to JAAS, so a change to the
// controllers in JAAS never shows up as drift.
func (r *jaasModelPlacementResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state jaasModelPlacementResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// Update is never expected to be called: every argument requires
// replacement and every computed attribute keeps its state value.
func (r *jaasModelPlacementResource) Update(_ context.Context, _ resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.AddError(
		"Provider Error, Update Not Supported",
		"The juju_jaas_model_placement resource cannot be updated in place, every change replaces it. "+
			"Please report this issue to the provider developers.",
	)
}

// Delete removes the resource from state. There is nothing to remove in
// JAAS.
func (r *jaasModelPlacementResource) Delete(_ context.Context, _ resource.DeleteRequest, _ *resource.DeleteResponse) {
}

// ImportState rejects imports. The resource records a selection made when it
// was created, so there is nothing in JAAS to import.
func (r *jaasModelPlacementResource) ImportState(_ context.Context, _ resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.AddError(
		"Import Not Supported",
		"The juju_jaas_model_placement resource cannot be imported. It records the controller selected "+
			"when it was created, which does not exist in JAAS. Create a new placement instead.",
	)
}

// controllerMajorMinor returns the major.minor part of a controller agent
// version, for example "4.1" for "4.1.3".
func controllerMajorMinor(agentVersion string) (string, error) {
	v, err := version.Parse(agentVersion)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d.%d", v.Major, v.Minor), nil
}
