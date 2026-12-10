// Copyright 2023 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/juju/names/v5"

	"github.com/juju/terraform-provider-juju/internal/juju"
	"github.com/juju/terraform-provider-juju/internal/retry"
	"github.com/juju/terraform-provider-juju/internal/wait"
)

// Ensure provider defined types fully satisfy framework interfaces.
var _ resource.Resource = &offerResource{}
var _ resource.ResourceWithConfigure = &offerResource{}
var _ resource.ResourceWithImportState = &offerResource{}
var _ resource.ResourceWithUpgradeState = &offerResource{}
var _ resource.ResourceWithIdentity = &offerResource{}

// NewOfferResource returns an offer resource.
func NewOfferResource() resource.Resource {
	return &offerResource{}
}

type offerResource struct {
	client *juju.Client
	config juju.Config

	// subCtx is the context created with the new tflog subsystem for applications.
	subCtx context.Context
}

type offerResourceModel struct {
	OfferName       types.String `tfsdk:"name"`
	ApplicationName types.String `tfsdk:"application_name"`
	URL             types.String `tfsdk:"url"`
	// ID required by the testing framework
	ID types.String `tfsdk:"id"`
}

type offerResourceModelV0 struct {
	offerResourceModel
	ModelName    types.String `tfsdk:"model"`
	EndpointName types.String `tfsdk:"endpoint"`
}

type offerResourceModelV1 struct {
	offerResourceModel
	ModelName types.String `tfsdk:"model"`
	Endpoints types.Set    `tfsdk:"endpoints"`
}

type offerResourceModelV2 struct {
	offerResourceModel
	ModelUUID         types.String   `tfsdk:"model_uuid"`
	Endpoints         types.Set      `tfsdk:"endpoints"`
	AllowForceDestroy types.Bool     `tfsdk:"allow_force_destroy"`
	Timeouts          timeouts.Value `tfsdk:"timeouts"`
}

type offerResourceIdentityModel struct {
	ID types.String `tfsdk:"id"`
}

// Metadata implements resource.ResourceWithConfigure interface.
func (o *offerResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_offer"
}

// IdentitySchema defines the schema for the resource's identity, which is used during import operations to uniquely identify the resource.
func (o *offerResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identityschema.Schema{
		Attributes: map[string]identityschema.Attribute{
			"id": identityschema.StringAttribute{
				RequiredForImport: true,
			},
		},
	}
}

const (
	defaultOfferCreateTimeout = 1 * time.Minute
	defaultOfferDeleteTimeout = 5 * time.Minute
)

// Schema implements resource.ResourceWithConfigure interface.
func (o *offerResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version:     2,
		Description: "A resource that represent a Juju Offer.",
		Attributes: map[string]schema.Attribute{
			"model_uuid": schema.StringAttribute{
				Description: "The UUID of the model to operate in. Changing this value will cause the" +
					" offer to be destroyed and recreated by terraform.",
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{
					ValidatorMatchString(names.IsValidModel, "must be a valid UUID"),
				},
			},
			"name": schema.StringAttribute{
				Description: "The name of the offer. Changing this value will cause the offer" +
					" to be destroyed and recreated by terraform.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
					stringplanmodifier.RequiresReplaceIfConfigured(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"application_name": schema.StringAttribute{
				Description: "The name of the application. Changing this value will cause the offer" +
					" to be destroyed and recreated by terraform.",
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"endpoints": schema.SetAttribute{
				ElementType: types.StringType,
				Description: "The endpoint names. Changing this value will cause the offer" +
					" to be destroyed and recreated by terraform.",
				PlanModifiers: []planmodifier.Set{
					setplanmodifier.RequiresReplace(),
				},
				Required: true,
			},
			"url": schema.StringAttribute{
				Description: "The offer URL.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"id": schema.StringAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"allow_force_destroy": schema.BoolAttribute{
				Description: "Allows the offer to be force-destroyed if it has active connections. " +
					"Force destroy may not actually be used if not necessary.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
		},
		Blocks: map[string]schema.Block{
			"timeouts": timeouts.Block(ctx, timeouts.Opts{
				Create: true,
				Delete: true,
			}),
		},
	}
}

func (o *offerResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	// Prevent panic if the provider has not been configured.
	if o.client == nil {
		addClientNotConfiguredError(&resp.Diagnostics, "offer", "create")
		return
	}

	var plan offerResourceModelV2

	// Read Terraform configuration from the request into the model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	defaultCreate := o.config.DefaultCreateTimeout
	if defaultCreate == 0 {
		defaultCreate = defaultOfferCreateTimeout
	}
	createTimeout, diags := plan.Timeouts.Create(ctx, defaultCreate)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()

	modelUUID := plan.ModelUUID.ValueString()

	//here we verify if the name property is set, if not, set it to the application name
	offerName := plan.OfferName.ValueString()
	if offerName == "" {
		offerName = plan.ApplicationName.ValueString()
	}

	var endpoints []string
	diag := plan.Endpoints.ElementsAs(ctx, &endpoints, false)
	if diag.HasError() {
		resp.Diagnostics.Append(diag...)
		return
	}

	response, errs := o.client.Offers.CreateOffer(ctx, &juju.CreateOfferInput{
		ModelUUID:       modelUUID,
		Name:            offerName,
		ApplicationName: plan.ApplicationName.ValueString(),
		Endpoints:       endpoints,
		OfferOwner:      o.client.Username(),
	})
	if errs != nil {
		// TODO 10-Aug-2023
		// Fix client.Offers.CreateOffer to only return a single error. The juju api method
		// accepts multiple input, thus returns multiple errors, one per input. The internal/juju
		// code should handle this without leaking to the provider code.
		//
		// Why do we pass the CreateOfferInput as a pointer?
		for _, err := range errs {
			resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to create offer, got error: %s", err))
		}
		return
	}
	o.trace(fmt.Sprintf("create offer %q at %q", response.Name, response.OfferURL))

	plan.OfferName = types.StringValue(response.Name)
	plan.URL = types.StringValue(response.OfferURL)
	plan.ID = types.StringValue(response.OfferURL)

	// Set the plan onto the Terraform state
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)

	identity := offerResourceIdentityModel{
		ID: types.StringValue(response.OfferURL),
	}
	resp.Diagnostics.Append(resp.Identity.Set(ctx, identity)...)
}

func (o *offerResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	// Prevent panic if the provider has not been configured.
	if o.client == nil {
		addClientNotConfiguredError(&resp.Diagnostics, "offer", "read")
		return
	}
	var state offerResourceModelV2

	// Get the Terraform state from the request into the plan
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	response, err := o.client.Offers.ReadOffer(ctx, &juju.ReadOfferInput{
		OfferURL:     state.ID.ValueString(),
		GetModelUUID: true,
	})
	if err != nil {
		resp.Diagnostics.Append(handleOfferNotFoundError(ctx, err, &resp.State)...)
		return
	}

	o.trace(fmt.Sprintf("read offer %q at %q", response.Name, response.OfferURL))

	state.ModelUUID = types.StringValue(response.ModelUUID)
	state.OfferName = types.StringValue(response.Name)
	state.ApplicationName = types.StringValue(response.ApplicationName)
	endpointSet, diags := types.SetValueFrom(ctx, types.StringType, response.Endpoints)
	if diags.HasError() {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to convert endpoints to set, got error: %s", err))
		return
	}
	state.Endpoints = endpointSet
	state.URL = types.StringValue(response.OfferURL)
	state.ID = types.StringValue(response.OfferURL)
	// Juju does not store this Terraform-only deletion option. Restore the
	// schema default after import (and for legacy state that omitted it), while
	// preserving an explicitly configured value in normal state refreshes.
	if state.AllowForceDestroy.IsNull() {
		state.AllowForceDestroy = types.BoolValue(false)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)

	identity := offerResourceIdentityModel{
		ID: types.StringValue(response.OfferURL),
	}
	resp.Diagnostics.Append(resp.Identity.Set(ctx, identity)...)
}

func (o *offerResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan offerResourceModelV2
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Only allow_force_destroy and timeouts can change without triggering
	// a replace, so just persist the new plan values to state.
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete is called when the provider must delete the resource. Config
// values may be read from the DeleteRequest.
//
// If execution completes without error, the framework will automatically
// call DeleteResponse.State.RemoveResource(), so it can be omitted
// from provider logic.
//
// Juju refers to deletion as "destroy" so we call the Destroy function of our client here rather than delete
// This function remains named Delete for parity across the provider and to stick within terraform naming conventions
func (o *offerResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	// Prevent panic if the provider has not been configured.
	if o.client == nil {
		addClientNotConfiguredError(&resp.Diagnostics, "offer", "delete")
		return
	}
	var state offerResourceModelV2

	// Get the Terraform state from the request into the plan
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	defaultDelete := o.config.DefaultDeleteTimeout
	if defaultDelete == 0 {
		defaultDelete = defaultOfferDeleteTimeout
	}
	deleteTimeout, diags := state.Timeouts.Delete(ctx, defaultDelete)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	offerURL := state.URL.ValueString()

	_, err := retry.RetryOnErrors(retry.RetryOnErrorsCfg[*juju.DestroyOfferInput, struct{}]{
		Context: ctx,
		Input:   &juju.DestroyOfferInput{OfferURL: offerURL},
		Do: func(ctx context.Context, input *juju.DestroyOfferInput) (struct{}, error) {
			return struct{}{}, o.client.Offers.DestroyOffer(ctx, input)
		},
		RetriableErrors: []error{juju.OfferHasConnectionsError},
		RetryConf: &wait.RetryConf{
			Delay:       time.Second,
			MaxDelay:    juju.OfferApiTickWait,
			MaxDuration: deleteTimeout,
		},
		Logf: o.trace,
	})
	if err != nil {
		if !retry.IsDurationExceeded(err) {
			resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to delete offer, got error: %s", retry.LastError(err)))
			return
		}

		if !state.AllowForceDestroy.ValueBool() {
			resp.Diagnostics.AddError("Client Error", fmt.Sprintf(
				"offer %q still has connection(s) after timeout; remove integrations consuming this offer first",
				offerURL,
			))
			return
		}

		o.trace(fmt.Sprintf("offer %q still has active connections after timeout; force destroying", offerURL))
		if err := o.client.Offers.DestroyOffer(ctx, &juju.DestroyOfferInput{
			OfferURL: offerURL,
			Force:    true,
		}); err != nil {
			resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to force delete offer, got error: %s", err))
			return
		}
	}
	o.trace(fmt.Sprintf("deleted offer resource %q", offerURL))
}

func (o *offerResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	// Prevent panic if the provider has not been configured.
	if req.ProviderData == nil {
		return
	}

	provider, diags := getProviderData(req, false)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	o.client = provider.Client
	o.config = provider.Config
	// Create the local logging subsystem here, using the TF context when creating it.
	o.subCtx = tflog.NewSubsystem(ctx, LogResourceOffer)
}

// ImportState imports the resource state from the given ID.
// The ID is expected to be `offer_url`.
func (o *offerResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughWithIdentity(ctx, path.Root("id"), path.Root("id"), req, resp)
}

// UpgradeState upgrades the state of the offer resource.
func (o *offerResource) UpgradeState(ctx context.Context) map[int64]resource.StateUpgrader {
	return map[int64]resource.StateUpgrader{
		// Upgrade from `endpoint` to `endpoints` attribute.
		0: {
			PriorSchema: offerV0Schema(),
			StateUpgrader: func(ctx context.Context, req resource.UpgradeStateRequest, resp *resource.UpgradeStateResponse) {
				var offerV0 offerResourceModelV0
				resp.Diagnostics.Append(req.State.Get(ctx, &offerV0)...)
				if resp.Diagnostics.HasError() {
					return
				}

				offerV1 := o.offerV0ToV1(offerV0)
				offerV2 := o.offerV1ToV2(ctx, offerV1, resp)
				if resp.Diagnostics.HasError() {
					return
				}

				resp.Diagnostics.Append(resp.State.Set(ctx, offerV2)...)
			},
		},
		1: {
			PriorSchema: offerV1Schema(),
			StateUpgrader: func(ctx context.Context, req resource.UpgradeStateRequest, resp *resource.UpgradeStateResponse) {
				offerV1 := offerResourceModelV1{}
				resp.Diagnostics.Append(req.State.Get(ctx, &offerV1)...)
				if resp.Diagnostics.HasError() {
					return
				}

				offerV2 := o.offerV1ToV2(ctx, offerV1, resp)
				if resp.Diagnostics.HasError() {
					return
				}

				resp.Diagnostics.Append(resp.State.Set(ctx, offerV2)...)
			},
		},
	}
}

// offerV0ToV1 converts an offer resource model from v0 to v1.
// It converts the `endpoint` attribute to the `endpoints` attribute.
func (o *offerResource) offerV0ToV1(offerV0 offerResourceModelV0) offerResourceModelV1 {
	endpoints := []string{}
	if !offerV0.EndpointName.IsNull() {
		endpoints = append(endpoints, offerV0.EndpointName.ValueString())
	}

	endpointsSet, _ := types.SetValueFrom(context.Background(), types.StringType, endpoints)

	return offerResourceModelV1{
		ModelName:          offerV0.ModelName,
		Endpoints:          endpointsSet,
		offerResourceModel: offerV0.offerResourceModel,
	}
}

// offerV1ToV2 converts an offer resource model from v1 to v2.
// It converts the `model` attribute to `model_uuid` and ensures the model UUID is
// fetched using the Juju client.
func (o *offerResource) offerV1ToV2(ctx context.Context, offerV1 offerResourceModelV1, resp *resource.UpgradeStateResponse) offerResourceModelV2 {
	modelUUID, err := o.client.Models.ModelUUID(ctx, offerV1.ModelName.ValueString(), "")
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to get model UUID for model %q, got error: %s", offerV1.ModelName.ValueString(), err))
		return offerResourceModelV2{}
	}

	return offerResourceModelV2{
		ModelUUID:         types.StringValue(modelUUID),
		Endpoints:         offerV1.Endpoints,
		AllowForceDestroy: types.BoolNull(),
		Timeouts: timeouts.Value{
			Object: types.ObjectNull(map[string]attr.Type{
				"create": types.StringType,
				"delete": types.StringType,
			}),
		},
		offerResourceModel: offerV1.offerResourceModel,
	}
}

func offerV0Schema() *schema.Schema {
	return &schema.Schema{
		Attributes: map[string]schema.Attribute{
			"model": schema.StringAttribute{
				Required: true,
			},
			"name": schema.StringAttribute{
				Optional: true,
				Computed: true,
			},
			"application_name": schema.StringAttribute{
				Required: true,
			},
			"endpoint": schema.StringAttribute{
				Optional: true,
			},
			"url": schema.StringAttribute{
				Computed: true,
			},
			"id": schema.StringAttribute{
				Computed: true,
			},
		},
	}
}

func offerV1Schema() *schema.Schema {
	return &schema.Schema{
		Attributes: map[string]schema.Attribute{
			"model": schema.StringAttribute{
				Required: true,
			},
			"name": schema.StringAttribute{
				Optional: true,
				Computed: true,
			},
			"application_name": schema.StringAttribute{
				Required: true,
			},
			"endpoints": schema.SetAttribute{
				ElementType: types.StringType,
				Required:    true,
			},
			"url": schema.StringAttribute{
				Computed: true,
			},
			"id": schema.StringAttribute{
				Computed: true,
			},
		},
	}
}

func (o *offerResource) trace(msg string, additionalFields ...map[string]interface{}) {
	if o.subCtx == nil {
		return
	}

	//SubsystemTrace(subCtx, "my-subsystem", "hello, world", map[string]interface{}{"foo": 123})
	// Output:
	// {"@level":"trace","@message":"hello, world","@module":"provider.my-subsystem","foo":123}
	tflog.SubsystemTrace(o.subCtx, LogResourceOffer, msg, additionalFields...)
}

func isOfferNotFound(err error) bool {
	return strings.Contains(err.Error(), "expected to find one result for url")
}

func handleOfferNotFoundError(ctx context.Context, err error, st *tfsdk.State) diag.Diagnostics {
	if isOfferNotFound(err) {
		var diags diag.Diagnostics
		diags.AddWarning("Offer removed from state", fmt.Sprintf("The offer was removed from Terraform state after a read error: %s", err))
		st.RemoveResource(ctx)
		return diags
	}

	var diags diag.Diagnostics
	diags.AddError("Client Error", err.Error())
	return diags
}
