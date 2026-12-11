// Copyright 2024 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/juju/names/v5"
	"github.com/juju/terraform-provider-juju/internal/juju"
)

// Ensure provider defined types fully satisfy framework interfaces.
var _ resource.Resource = &secretResource{}
var _ resource.ResourceWithConfigure = &secretResource{}
var _ resource.ResourceWithImportState = &secretResource{}
var _ resource.ResourceWithUpgradeState = &secretResource{}
var _ resource.ResourceWithIdentity = &secretResource{}
var _ resource.ResourceWithConfigValidators = &secretResource{}
var _ resource.ResourceWithModifyPlan = &secretResource{}

// NewSecretResource returns a secret resource.
func NewSecretResource() resource.Resource {
	return &secretResource{}
}

type secretResource struct {
	client *juju.Client

	// subCtx is the context created with the new tflog subsystem for applications.
	subCtx context.Context
}

// secretResourceModelCommon holds the secret attributes that are common to
// every schema version. It is embedded in the versioned models so the fields
// are defined once.
type secretResourceModelCommon struct {
	// Name of the secret to be updated or removed. This attribute is required for 'update' and 'remove' actions.
	Name types.String `tfsdk:"name"`
	// Value of the secret to be added or updated. This attribute is required for 'add' and 'update' actions.
	// Template: [<key>[#base64]]=<value>[ ...]
	Value types.Map `tfsdk:"value"`
	// SecretId is the ID of the secret to be updated or removed. This attribute is required for 'update' and 'remove' actions.
	SecretId types.String `tfsdk:"secret_id"`
	// SecretURI is the URI of the secret e.g. `secret:coj8mulh8b41e8nv6p90` as a convenience for users.
	SecretURI types.String `tfsdk:"secret_uri"`
	// Info is the description of the secret. This attribute is optional for all actions.
	Info types.String `tfsdk:"info"`
	// ID is used during terraform import.
	ID types.String `tfsdk:"id"`
}

type secretResourceModel struct {
	secretResourceModelCommon
	// ValueWO is the write-only equivalent of Value. Its content is never
	// persisted to Terraform state; it is read from the configuration only.
	ValueWO types.Map `tfsdk:"value_wo"`
	// ValueWOVersion triggers an update of the write-only ValueWO. Bump this
	// whenever the underlying write-only value changes.
	ValueWOVersion types.Int64 `tfsdk:"value_wo_version"`
}

// secretResourceModelV0 describes the secret data model for schema version 0.
// Its fields must match the v0 prior schema exactly, as the framework requires
// a strict match when reading prior state into the struct.
type secretResourceModelV0 struct {
	secretResourceModelCommon
	// Model to which the secret belongs. This attribute is required for all actions.
	Model types.String `tfsdk:"model"`
}

type secretResourceModelV1 struct {
	secretResourceModel
	// ModelUUID to which the secret belongs. This attribute is required for all actions.
	ModelUUID types.String `tfsdk:"model_uuid"`
}

type secretResourceIdentityModel struct {
	ID types.String `tfsdk:"id"`
}

// IdentitySchema implements [resource.ResourceWithIdentity].
func (s *secretResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identityschema.Schema{
		Attributes: map[string]identityschema.Attribute{
			"id": identityschema.StringAttribute{
				RequiredForImport: true,
			},
		},
	}
}

// ImportState reads the secret based on model UUID and secret name to be
// imported into terraform.
func (s *secretResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	idStr := ""

	if req.ID != "" {
		idStr = req.ID
	} else {
		var identityData secretResourceIdentityModel
		resp.Diagnostics.Append(req.Identity.Get(ctx, &identityData)...)
		if resp.Diagnostics.HasError() {
			return
		}

		idStr = identityData.ID.ValueString()
	}

	// Prevent panic if the provider has not been configured.
	if s.client == nil {
		addClientNotConfiguredError(&resp.Diagnostics, "secret", "import")
		return
	}

	// modelUUID:name
	parts := strings.Split(idStr, ":")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		resp.Diagnostics.AddError(
			"Unexpected Import Identifier",
			fmt.Sprintf("Expected import identifier with format: <modeluuid>:<secretname>. Got: %q", idStr),
		)
		return
	}
	modelUUID := parts[0]
	secretName := parts[1]

	readSecretOutput, err := s.client.Secrets.ReadSecret(ctx, &juju.ReadSecretInput{
		ModelUUID: modelUUID,
		Name:      &secretName,
	})
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to read secret for import, got error: %s", err))
		return
	}

	// Save the secret details into the Terraform state
	state := secretResourceModelV1{
		ModelUUID: types.StringValue(modelUUID),
		secretResourceModel: secretResourceModel{
			Name:      types.StringValue(readSecretOutput.Name),
			SecretId:  types.StringValue(readSecretOutput.SecretId),
			SecretURI: types.StringValue(readSecretOutput.SecretURI),
			ID:        types.StringValue(newSecretID(modelUUID, readSecretOutput.SecretId)),
			// value_wo is write-only and never read back; keep it a typed null
			// map so framework type verification succeeds on import.
			ValueWO: types.MapNull(types.StringType),
		},
	}

	if readSecretOutput.Info != "" {
		state.Info = types.StringValue(readSecretOutput.Info)
	}

	secretValue, errDiag := types.MapValueFrom(ctx, types.StringType, readSecretOutput.Value)
	resp.Diagnostics.Append(errDiag...)
	if resp.Diagnostics.HasError() {
		return
	}
	state.Value = secretValue

	// Save state into Terraform state
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)

	identity := secretResourceIdentityModel{
		ID: state.ID,
	}
	resp.Diagnostics.Append(resp.Identity.Set(ctx, identity)...)

	s.trace(fmt.Sprintf("import secret resource %q", state.SecretId))
}

// Metadata implements resource.ResourceWithConfigure interface.
func (s *secretResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_secret"
}

// ConfigValidators implements [resource.ResourceWithConfigValidators]. It
// enforces that exactly one of value or value_wo is supplied, and that
// value_wo_version is set whenever value_wo is used.
func (s *secretResource) ConfigValidators(_ context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.ExactlyOneOf(
			path.MatchRoot("value"),
			path.MatchRoot("value_wo"),
		),
		resourcevalidator.RequiredTogether(
			path.MatchRoot("value_wo"),
			path.MatchRoot("value_wo_version"),
		),
	}
}

// ModifyPlan validates write-only secret values only when their version changes.
func (s *secretResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}

	var plan secretResourceModelV1
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	valuePath := path.Root("value")
	if !plan.ValueWOVersion.IsNull() {
		if plan.ValueWOVersion.IsUnknown() {
			return
		}

		if !req.State.Raw.IsNull() {
			var state secretResourceModelV1
			resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
			if resp.Diagnostics.HasError() {
				return
			}

			if plan.ValueWOVersion.Equal(state.ValueWOVersion) {
				return
			}
		}
		valuePath = path.Root("value_wo")
	}

	var value types.Map
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, valuePath, &value)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(validateSecretValueMap(value, valuePath)...)
}

// Schema implements resource.ResourceWithConfigure interface.
func (s *secretResource) Schema(_ context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version:     1,
		Description: "A resource that represents a Juju secret.",
		Attributes: map[string]schema.Attribute{
			"model_uuid": schema.StringAttribute{
				Description: "The model in which the secret belongs. Changing this value will cause the secret" +
					" to be destroyed and recreated by terraform.",
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{
					ValidatorMatchString(names.IsValidModel, "must be a valid UUID"),
				},
			},
			"name": schema.StringAttribute{
				Description: "The name of the secret.",
				Optional:    true,
			},
			"value": schema.MapAttribute{
				Description: "The value map of the secret. There can be more than one key-value pair." +
					" Conflicts with value_wo; prefer value_wo for ephemeral/secret data that should" +
					" not be stored in Terraform state.",
				ElementType: types.StringType,
				Optional:    true,
				Sensitive:   true,
			},
			"value_wo": schema.MapAttribute{
				Description: "The write-only value map of the secret. Its content is never persisted to" +
					" Terraform state. Requires value_wo_version to be set; bump value_wo_version to" +
					" apply changes to this value. Requires Terraform >= 1.11.",
				ElementType: types.StringType,
				Optional:    true,
				WriteOnly:   true,
				Sensitive:   true,
			},
			"value_wo_version": schema.Int64Attribute{
				Description: "The version of value_wo. Increment this value to trigger an update of the" +
					" write-only secret value.",
				Optional: true,
			},
			"secret_id": schema.StringAttribute{
				Description: "The ID of the secret. E.g. coj8mulh8b41e8nv6p90",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"secret_uri": schema.StringAttribute{
				Description: "The URI of the secret. E.g. secret:coj8mulh8b41e8nv6p90",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"info": schema.StringAttribute{
				Description: "The description of the secret.",
				Optional:    true,
			},
			"id": schema.StringAttribute{
				Description: "The ID of the secret. Used for terraform import.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
		},
	}
}

// Configure sets up the Juju client for the secret resource.
func (s *secretResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	// Prevent panic if the provider has not been configured.
	if req.ProviderData == nil {
		return
	}

	provider, diags := getProviderData(req, false)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	s.client = provider.Client
	// Create the local logging subsystem here, using the TF context when creating it.
	s.subCtx = tflog.NewSubsystem(ctx, LogResourceSecret)
}

// Create creates a new secret in the Juju model.
func (s *secretResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	// Prevent panic if the provider has not been configured.
	if s.client == nil {
		addClientNotConfiguredError(&resp.Diagnostics, "secret", "create")
		return
	}

	var plan secretResourceModelV1

	// Read Terraform plan into the model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	s.trace(fmt.Sprintf("creating secret resource %q", plan.Name.ValueString()))

	secretValue, diags := s.resolveSecretValue(ctx, plan, req.Config)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	createSecretOutput, err := s.client.Secrets.CreateSecret(ctx,
		&juju.CreateSecretInput{
			ModelUUID: plan.ModelUUID.ValueString(),
			Name:      plan.Name.ValueString(),
			Value:     secretValue,
			Info:      plan.Info.ValueString(),
		},
	)
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to add secret, got error: %s", err))
		return
	}

	plan.SecretId = types.StringValue(createSecretOutput.SecretId)
	plan.SecretURI = types.StringValue(createSecretOutput.SecretURI)
	plan.ID = types.StringValue(newSecretID(plan.ModelUUID.ValueString(), plan.SecretId.ValueString()))
	s.trace(fmt.Sprintf("saving secret resource %q", plan.SecretId.ValueString()),
		map[string]interface{}{
			"secretID": plan.SecretId.ValueString(),
			"name":     plan.Name.ValueString(),
			"model":    plan.ModelUUID.ValueString(),
			"info":     plan.Info.ValueString(),
			"id":       plan.ID.ValueString(),
		})
	// Save plan into Terraform state
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)

	identity := secretResourceIdentityModel{
		ID: plan.ID,
	}
	resp.Diagnostics.Append(resp.Identity.Set(ctx, identity)...)

	s.trace(fmt.Sprintf("created secret resource %s", plan.SecretId))
}

// Read reads the details of a secret in the Juju model.
func (s *secretResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	// Prevent panic if the provider has not been configured.
	if s.client == nil {
		addClientNotConfiguredError(&resp.Diagnostics, "secret", "read")
		return
	}

	var state secretResourceModelV1

	// Read Terraform configuration state into the model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	s.trace(fmt.Sprintf("reading secret resource %q", state.SecretId))

	readSecretOutput, err := s.client.Secrets.ReadSecret(ctx, &juju.ReadSecretInput{
		SecretId:  state.SecretId.ValueString(),
		ModelUUID: state.ModelUUID.ValueString(),
	})
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to read secret, got error: %s", err))
		return
	}

	// Save the secret details into the Terraform state
	state.SecretId = types.StringValue(readSecretOutput.SecretId)
	if !state.Name.IsNull() {
		state.Name = types.StringValue(readSecretOutput.Name)
	}
	if !state.Info.IsNull() {
		state.Info = types.StringValue(readSecretOutput.Info)
	}
	state.SecretURI = types.StringValue(readSecretOutput.SecretURI)
	state.ID = types.StringValue(newSecretID(state.ModelUUID.ValueString(), readSecretOutput.SecretId))

	// Only refresh value when the plain (non write-only) value attribute is in
	// use. When value_wo is used, value is null in state and must stay null.
	if !state.Value.IsNull() {
		secretValue, errDiag := types.MapValueFrom(ctx, types.StringType, readSecretOutput.Value)
		resp.Diagnostics.Append(errDiag...)
		if resp.Diagnostics.HasError() {
			return
		}
		state.Value = secretValue
	}

	// Save state into Terraform state
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)

	identity := secretResourceIdentityModel{
		ID: state.ID,
	}
	resp.Diagnostics.Append(resp.Identity.Set(ctx, identity)...)

	s.trace(fmt.Sprintf("read secret resource %s", state.SecretId))
}

// Update updates the details of a secret in the Juju model.
func (s *secretResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	// Prevent panic if the provider has not been configured.
	if s.client == nil {
		addClientNotConfiguredError(&resp.Diagnostics, "secret", "update")
		return
	}

	var plan, state secretResourceModelV1

	// Read Terraform plan and state into the model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	s.trace(fmt.Sprintf("updating secret resource %q", state.SecretId))

	var err error
	noChange := true

	var updatedSecretInput juju.UpdateSecretInput

	updatedSecretInput.ModelUUID = state.ModelUUID.ValueString()
	updatedSecretInput.SecretId = state.SecretId.ValueString()

	// Check if the secret name has changed
	if !plan.Name.Equal(state.Name) {
		noChange = false
		state.Name = plan.Name
		updatedSecretInput.Name = plan.Name.ValueStringPointer()
	}

	// Check if the secret value has changed. The write-only value_wo cannot be
	// compared directly (it is always null in state), so a change to
	// value_wo_version triggers re-sending value_wo. Otherwise the plain value
	// attribute is compared as before.
	if !plan.ValueWOVersion.IsNull() {
		// Switching to or already using value_wo: ensure value is nulled out in
		// state so the framework sees a consistent null for the sensitive
		// attribute (handles the value → value_wo transition).
		state.Value = types.MapNull(types.StringType)
		if !plan.ValueWOVersion.Equal(state.ValueWOVersion) {
			noChange = false
			state.ValueWOVersion = plan.ValueWOVersion

			var valueWO map[string]string
			resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("value_wo"), &valueWO)...)
			if resp.Diagnostics.HasError() {
				return
			}
			updatedSecretInput.Value = &valueWO
		}
	} else {
		// Switching to or already using plain value: ensure value_wo_version is
		// nulled out in state (handles the value_wo → value transition).
		noChange = false
		state.ValueWOVersion = types.Int64Null()

		if !plan.Value.Equal(state.Value) {
			noChange = false
			resp.Diagnostics.Append(plan.Value.ElementsAs(ctx, &state.Value, false)...)
			if resp.Diagnostics.HasError() {
				return
			}
			resp.Diagnostics.Append(plan.Value.ElementsAs(ctx, &updatedSecretInput.Value, false)...)
			if resp.Diagnostics.HasError() {
				return
			}
		}
	}

	// Check if the secret info has changed
	if !plan.Info.Equal(state.Info) {
		noChange = false
		state.Info = plan.Info
		updatedSecretInput.Info = plan.Info.ValueStringPointer()
	}

	if noChange {
		return
	}

	err = s.client.Secrets.UpdateSecret(ctx, &updatedSecretInput)
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to update secret, got error: %s", err))
		return
	}

	// Save updated data into Terraform state
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)

	s.trace(fmt.Sprintf("updated secret resource %s", state.SecretId))
}

// Delete removes a secret from the Juju model.
func (s *secretResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	// Prevent panic if the provider has not been configured.
	if s.client == nil {
		addClientNotConfiguredError(&resp.Diagnostics, "secret", "delete")
		return
	}

	var state secretResourceModelV1

	// Read Terraform configuration state into the model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	s.trace(fmt.Sprintf("deleting secret resource %q", state.SecretId))

	err := s.client.Secrets.DeleteSecret(ctx, &juju.DeleteSecretInput{
		ModelUUID: state.ModelUUID.ValueString(),
		SecretId:  state.SecretId.ValueString(),
	})
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to delete secret, got error: %s", err))
		return
	}

	s.trace(fmt.Sprintf("deleted secret resource %s", state.SecretId))
}

func (s *secretResource) trace(msg string, additionalFields ...map[string]interface{}) {
	if s.subCtx == nil {
		return
	}
	tflog.SubsystemTrace(s.subCtx, LogResourceSecret, msg, additionalFields...)
}

// resolveSecretValue returns the secret value to send to Juju, reading from the
// write-only value_wo attribute (via config) when value_wo_version is set, and
// otherwise from the plain value attribute in the plan.
func (s *secretResource) resolveSecretValue(
	ctx context.Context,
	plan secretResourceModelV1,
	config tfsdk.Config,
) (map[string]string, diag.Diagnostics) {
	var diags diag.Diagnostics
	secretValue := make(map[string]string)

	if !plan.ValueWOVersion.IsNull() {
		diags.Append(config.GetAttribute(ctx, path.Root("value_wo"), &secretValue)...)
		return secretValue, diags
	}

	diags.Append(plan.Value.ElementsAs(ctx, &secretValue, false)...)
	return secretValue, diags
}

func newSecretID(modelUUID, secret string) string {
	return fmt.Sprintf("%s:%s", modelUUID, secret)
}

// UpgradeState upgrades the state of the secret resource.
func (o *secretResource) UpgradeState(ctx context.Context) map[int64]resource.StateUpgrader {
	return map[int64]resource.StateUpgrader{
		0: {
			PriorSchema: secretV0Schema(),
			StateUpgrader: func(ctx context.Context, req resource.UpgradeStateRequest, resp *resource.UpgradeStateResponse) {
				var priorStateData secretResourceModelV0

				resp.Diagnostics.Append(req.State.Get(ctx, &priorStateData)...)
				if resp.Diagnostics.HasError() {
					return
				}

				modelStr := priorStateData.Model.ValueString()
				modelUUID, err := o.client.Models.ModelUUID(ctx, modelStr, "")
				if err != nil {
					resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to get model UUID for model %q, got error: %s", modelStr, err))
					return
				}

				newID := newSecretID(modelUUID, priorStateData.SecretId.ValueString())
				priorStateData.ID = types.StringValue(newID)

				upgradedStateData := secretResourceModelV1{
					ModelUUID: types.StringValue(modelUUID),
					secretResourceModel: secretResourceModel{
						secretResourceModelCommon: priorStateData.secretResourceModelCommon,
						ValueWO:                   types.MapNull(types.StringType),
						ValueWOVersion:            types.Int64Null(),
					},
				}

				resp.Diagnostics.Append(resp.State.Set(ctx, upgradedStateData)...)
			},
		},
	}
}

// secretV0Schema is the schema for version 0 of the secret resource.
// It is used to upgrade the state of the resource when the schema version changes.
func secretV0Schema() *schema.Schema {
	return &schema.Schema{
		Attributes: map[string]schema.Attribute{
			"model": schema.StringAttribute{
				Required: true,
			},
			"name": schema.StringAttribute{
				Optional: true,
			},
			"value": schema.MapAttribute{
				ElementType: types.StringType,
				Required:    true,
				Sensitive:   true,
			},
			"secret_id": schema.StringAttribute{
				Computed: true,
			},
			"secret_uri": schema.StringAttribute{
				Computed: true,
			},
			"info": schema.StringAttribute{
				Optional: true,
			},
			"id": schema.StringAttribute{
				Computed: true,
			},
		},
	}
}
