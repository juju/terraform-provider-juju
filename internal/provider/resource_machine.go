// Copyright 2023 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/juju/clock"
	"github.com/juju/juju/core/status"
	"github.com/juju/names/v5"

	"github.com/juju/terraform-provider-juju/internal/juju"
	"github.com/juju/terraform-provider-juju/internal/wait"
)

const (
	defaultCreateTimeout = 30 * time.Minute
)

// Ensure provider defined types fully satisfy framework interfaces.
var _ resource.Resource = &machineResource{}
var _ resource.ResourceWithConfigure = &machineResource{}
var _ resource.ResourceWithImportState = &machineResource{}
var _ resource.ResourceWithUpgradeState = &machineResource{}

// NewMachineResource returns a new machine resource.
func NewMachineResource() resource.Resource {
	return &machineResource{}
}

type machineResource struct {
	client *juju.Client
	config juju.Config

	// subCtx is the context created with the new tflog subsystem for applications.
	subCtx context.Context
}

// machineResourceModelCommon holds the machine attributes that are common to
// every schema version. It is embedded in the versioned models so the fields
// are defined once.
type machineResourceModelCommon struct {
	Annotations     types.Map              `tfsdk:"annotations"`
	Name            types.String           `tfsdk:"name"`
	Constraints     CustomConstraintsValue `tfsdk:"constraints"`
	Disks           types.String           `tfsdk:"disks"`
	Base            types.String           `tfsdk:"base"`
	Placement       types.String           `tfsdk:"placement"`
	MachineID       types.String           `tfsdk:"machine_id"`
	SSHAddress      types.String           `tfsdk:"ssh_address"`
	PublicKeyFile   types.String           `tfsdk:"public_key_file"`
	PrivateKeyFile  types.String           `tfsdk:"private_key_file"`
	Hostname        types.String           `tfsdk:"hostname"`
	WaitForHostname types.Bool             `tfsdk:"wait_for_hostname"`
	// ID required by the testing framework
	ID types.String `tfsdk:"id"`
}

type machineResourceModel struct {
	machineResourceModelCommon
	InstanceID types.String   `tfsdk:"instance_id"`
	Timeouts   timeouts.Value `tfsdk:"timeouts"`
}

// machineResourceModelV0 describes the machine data model for schema version 0.
// Its fields must match machineV0Schema exactly, as the framework requires a
// strict match when reading prior state into the struct.
type machineResourceModelV0 struct {
	machineResourceModelCommon
	Series    types.String `tfsdk:"series"`
	ModelName types.String `tfsdk:"model"`
}

type machineResourceModelV1 struct {
	machineResourceModel
	ModelUUID types.String `tfsdk:"model_uuid"`
}

type machineResourceIdentityModel struct {
	ID types.String `tfsdk:"id"`
}

// Metadata sets the resource type name.
func (r *machineResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_machine"
}

// Configure enables provider-level data or clients to be set in the
// provider-defined DataSource type. It is separately executed for each
// ReadDataSource RPC.
func (r *machineResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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
	r.config = provider.Config
	// Create the local logging subsystem here, using the TF context when creating it.
	r.subCtx = tflog.NewSubsystem(ctx, LogResourceMachine)
}

const (
	// NameKey is the schema key for machine name.
	NameKey = "name"
	// ConstraintsKey is the schema key for machine constraints.
	ConstraintsKey = "constraints"
	// DisksKey is the schema key for disk constraints.
	DisksKey = "disks"
	// PlacementKey is the schema key for placement directives.
	PlacementKey = "placement"
	// BaseKey is the schema key for the machine base.
	BaseKey = "base"
	// MachineIDKey is the schema key for the machine ID.
	MachineIDKey = "machine_id"
	// InstanceIDKey is the schema key for the machine instance ID.
	InstanceIDKey = "instance_id"
	// SSHAddressKey is the schema key for SSH address.
	SSHAddressKey = "ssh_address"
	// PrivateKeyFileKey is the schema key for the private key file.
	PrivateKeyFileKey = "private_key_file"
	// PublicKeyFileKey is the schema key for the public key file.
	PublicKeyFileKey = "public_key_file"
)

// Schema defines the resource schema.
func (r *machineResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version:     1,
		Description: "A resource that represents a Juju machine deployment. Refer to the juju add-machine CLI command for more information and limitations.",
		Attributes: map[string]schema.Attribute{
			"annotations": schema.MapAttribute{
				Description: "Annotations are key/value pairs that can be used to store additional information about the machine. May not contain dots (.) in keys.",
				Optional:    true,
				ElementType: types.StringType,
				PlanModifiers: []planmodifier.Map{
					mapplanmodifier.UseStateForUnknown(),
				},
			},
			NameKey: schema.StringAttribute{
				Description: "A name for the machine resource in Terraform.",
				Optional:    true,
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"model_uuid": schema.StringAttribute{
				Description: "The Juju model's UUID to specify the model in which to add a new machine. " +
					"Changing this value will cause the machine to be destroyed and recreated by terraform.",
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{
					ValidatorMatchString(names.IsValidModel, "must be a valid UUID"),
				},
			},
			ConstraintsKey: schema.StringAttribute{
				CustomType: CustomConstraintsType{},
				Description: "Machine constraints that overwrite those available from 'juju get-model-constraints' " +
					"and provider's defaults. Changing this value will cause the application to be destroyed and" +
					" recreated by terraform.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIf(constraintsRequiresReplacefunc, "", ""),
				},
				Validators: []validator.String{
					stringvalidator.ConflictsWith(path.Expressions{
						path.MatchRoot(SSHAddressKey),
					}...),
				},
			},
			DisksKey: schema.StringAttribute{
				Description: "Storage constraints for disks to attach to the machine(s). Changing this" +
					" value will cause the machine to be destroyed and recreated by terraform.",
				Optional: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIfConfigured(),
				},
				Validators: []validator.String{
					stringvalidator.ConflictsWith(path.Expressions{
						path.MatchRoot(SSHAddressKey),
					}...),
				},
			},
			BaseKey: schema.StringAttribute{
				Description: "The operating system to install on the new machine(s). E.g. ubuntu@22.04. Changing this" +
					" value will cause the machine to be destroyed and recreated by terraform.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIfConfigured(),
					stringplanmodifier.UseStateForUnknown(),
				},
				Validators: []validator.String{
					stringvalidator.ConflictsWith(path.Expressions{
						path.MatchRoot(SSHAddressKey),
					}...),
					stringIsBaseValidator{},
				},
			},
			PlacementKey: schema.StringAttribute{
				Description: "Additional information about how to allocate the machine in the cloud. Changing" +
					" this value on a machine that already tracks a placement directive will cause the machine to" +
					" be destroyed and recreated by terraform. Note that Juju does not expose the placement" +
					" directive, so it cannot be read back: an imported machine has an empty placement in state" +
					" and will not be recreated when a placement is set in configuration.",
				Optional: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIf(placementRequiresReplacefunc,
						"If the placement directive changes on a machine that already tracks one, the machine is replaced.",
						"If the placement directive changes on a machine that already tracks one, the machine is replaced."),
					stringplanmodifier.UseStateForUnknown(),
				},
				Validators: []validator.String{
					stringvalidator.ConflictsWith(path.Expressions{
						path.MatchRoot(SSHAddressKey),
					}...),
				},
			},
			MachineIDKey: schema.StringAttribute{
				Description: "The id of the machine Juju creates.",
				Computed:    true,
				Optional:    false,
				Required:    false,
			},
			InstanceIDKey: schema.StringAttribute{
				Description: "The provider-specific instance id of the machine Juju creates.",
				Computed:    true,
			},
			SSHAddressKey: schema.StringAttribute{
				Description: "The user@host directive for manual provisioning an existing machine via ssh. " +
					"Requires public_key_file & private_key_file arguments. Changing this value will cause the" +
					" machine to be destroyed and recreated by terraform.",
				Optional: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIfConfigured(),
				},
				Validators: []validator.String{
					stringvalidator.ConflictsWith(path.Expressions{
						path.MatchRoot(BaseKey),
						path.MatchRoot(ConstraintsKey),
					}...),
					stringvalidator.AlsoRequires(path.Expressions{
						path.MatchRoot(PublicKeyFileKey),
						path.MatchRoot(PrivateKeyFileKey),
					}...),
				},
			},
			PublicKeyFileKey: schema.StringAttribute{
				Description: "The file path to read the public key from.",
				Optional:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIfConfigured(),
				},
				Validators: []validator.String{
					stringvalidator.AlsoRequires(path.Expressions{
						path.MatchRoot(SSHAddressKey),
						path.MatchRoot(PrivateKeyFileKey),
					}...),
				},
			},
			PrivateKeyFileKey: schema.StringAttribute{
				Description: "The file path to read the private key from.",
				Optional:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIfConfigured(),
				},
				Validators: []validator.String{
					stringvalidator.AlsoRequires(path.Expressions{
						path.MatchRoot(PublicKeyFileKey),
						path.MatchRoot(SSHAddressKey),
					}...),
				},
			},
			"hostname": schema.StringAttribute{
				Description: "The machine's hostname. This is set only if 'wait_for_hostname' is true.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"wait_for_hostname": schema.BoolAttribute{
				Description: "If true, waits for the machine's hostname to be set during creation. " +
					"A side effect is that this also waits for the machine to reach 'active' state in Juju.",
				Optional: true,
			},
			"id": schema.StringAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
		},
		Blocks: map[string]schema.Block{
			"timeouts": timeouts.Block(ctx, timeouts.Opts{
				Create: true,
			}),
		},
	}
}

// Create is called when the provider must create a new resource. Config
// and planned state values should be read from the
// CreateRequest and new state values set on the CreateResponse.
func (r *machineResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	// Prevent panic if the provider has not been configured.
	if r.client == nil {
		resp.Diagnostics.AddError(
			"Unconfigured HTTP Client",
			"Expected configured HTTP client. Please report this issue to the provider developers.",
		)
		return
	}

	var plan machineResourceModelV1
	// Read Terraform prior state data into the model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	response, err := r.client.Machines.CreateMachine(ctx, &juju.CreateMachineInput{
		Constraints:    plan.Constraints.ValueString(),
		ModelUUID:      plan.ModelUUID.ValueString(),
		Disks:          plan.Disks.ValueString(),
		Base:           plan.Base.ValueString(),
		SSHAddress:     plan.SSHAddress.ValueString(),
		Placement:      plan.Placement.ValueString(),
		PublicKeyFile:  plan.PublicKeyFile.ValueString(),
		PrivateKeyFile: plan.PrivateKeyFile.ValueString(),
	})
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to create machine, got error: %s", err))
		return
	}
	r.trace(fmt.Sprintf("created machine resource %q", response.ID))

	machineName := plan.Name.ValueString()
	if machineName == "" {
		machineName = fmt.Sprintf("machine-%s", response.ID)
	}

	id := newMachineID(plan.ModelUUID.ValueString(), response.ID, machineName)

	plan.ID = types.StringValue(id)
	plan.MachineID = types.StringValue(response.ID)
	plan.Name = types.StringValue(machineName)
	plan.Hostname = types.StringValue("")

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var annotations map[string]string
	resp.Diagnostics.Append(plan.Annotations.ElementsAs(ctx, &annotations, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if len(annotations) > 0 {
		err = r.client.Annotations.SetAnnotations(ctx, &juju.SetAnnotationsInput{
			ModelUUID:   plan.ModelUUID.ValueString(),
			Annotations: annotations,
			EntityTag:   names.NewMachineTag(response.ID),
		})
		if err != nil {
			resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to set annotations for machine %q, got error: %s", response.ID, err))
			return
		}
	}

	defaultCreate := r.config.DefaultCreateTimeout
	if defaultCreate == 0 {
		defaultCreate = defaultCreateTimeout
	}
	createTimeout, diags := plan.Timeouts.Create(ctx, defaultCreate)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	waitForHostname := plan.WaitForHostname.ValueBool()
	modelUUID := plan.ModelUUID.ValueString()
	readResponse, err := waitForMachine(ctx, r.client, waitForHostname, modelUUID, response.ID, createTimeout, r.trace)
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to wait for machine %q readiness, got error: %s", response.ID, err))
		return
	}

	plan.Base = types.StringValue(readResponse.Base)
	plan.Hostname = types.StringValue(readResponse.Hostname)
	plan.Constraints = NewNormalizedCustomConstraintsValue(readResponse.Constraints)
	plan.InstanceID = types.StringValue(readResponse.InstanceID)

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)

	identity := machineResourceIdentityModel{
		ID: types.StringValue(id),
	}
	resp.Diagnostics.Append(resp.Identity.Set(ctx, identity)...)
}

func waitForMachine(ctx context.Context, client *juju.Client, waitForHostname bool, modelUUID, machineID string, timeout time.Duration, logFn wait.LogFunc) (*juju.ReadMachineResponse, error) {
	asserts := []wait.Assert[*juju.ReadMachineResponse]{assertMachineRunning, assertInstanceIDPopulated}
	if waitForHostname {
		asserts = append(asserts, assertHostnamePopulated)
	}
	readResponse, err := wait.WaitFor(wait.WaitForCfg[*juju.ReadMachineInput, *juju.ReadMachineResponse]{
		Context: ctx,
		GetData: client.Machines.ReadMachine,
		Input: &juju.ReadMachineInput{
			ModelUUID: modelUUID,
			ID:        machineID,
		},
		DataAssertions: asserts,
		NonFatalErrors: []error{juju.RetryReadError, juju.ConnectionRefusedError},
		RetryConf: &wait.RetryConf{
			MaxDuration: timeout,
			Delay:       juju.ReadModelDefaultInterval,
			Clock:       clock.WallClock,
		},
		Logf: logFn,
	})
	return readResponse, err
}

func readMachine(ctx context.Context, client *juju.Client, modelUUID, machineID string, waitForHostname bool, logFn wait.LogFunc) (*machineResourceModelV1, error) {
	// Prevent panic if the provider has not been configured.
	if client == nil {
		return nil, fmt.Errorf("unconfigured HTTP client: expected configured HTTP client")
	}

	// During import, we don't know whether to wait for the machine hostname.
	// So we opt not to wait, assuming the machine is ready.
	response, err := waitForMachine(ctx, client, false, modelUUID, machineID, defaultCreateTimeout, logFn)
	if err != nil {
		return nil, err
	}

	annotations, err := client.Annotations.GetAnnotations(ctx, &juju.GetAnnotationsInput{
		EntityTag: names.NewMachineTag(response.ID),
		ModelUUID: modelUUID,
	})
	if err != nil {
		return nil, fmt.Errorf(" to get machine's annotations, got error: %w", err)
	}
	annotationsValue := types.MapNull(types.StringType)
	if len(annotations.Annotations) > 0 {
		var diags diag.Diagnostics
		annotationsValue, diags = types.MapValueFrom(ctx, types.StringType, annotations.Annotations)
		if diags.HasError() {
			return nil, fmt.Errorf("unable to convert machine annotations: %v", diags.Errors())
		}
	}

	return &machineResourceModelV1{
		machineResourceModel: machineResourceModel{
			Annotations: annotationsValue,
			Base:        types.StringValue(response.Base),
			Constraints: NewNormalizedCustomConstraintsValue(response.Constraints),
			Hostname:    types.StringValue(response.Hostname),
			MachineID:   types.StringValue(response.ID),
			InstanceID:  types.StringValue(response.InstanceID),
		},
		ModelUUID: types.StringValue(modelUUID),
	}, nil
}

func IsMachineNotFound(err error) bool {
	return strings.Contains(err.Error(), "no status returned for machine")
}

// Read is called when the provider must read resource values in order
// to update state. Planned state values should be read from the
// ReadRequest and new state values set on the ReadResponse.
// Take the juju api input from the ID, it may not exist in the plan.
// Only set optional values if they exist.
func (r *machineResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	// Prevent panic if the provider has not been configured.
	if r.client == nil {
		resp.Diagnostics.AddError(
			"Unconfigured HTTP Client",
			"Expected configured HTTP client. Please report this issue to the provider developers.",
		)
		return
	}

	var data machineResourceModelV1
	// Read Terraform prior state data into the model
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	modelUUID, machineID, machineName := modelMachineIDAndName(data.ID.ValueString(), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	machine, err := readMachine(ctx, r.client, modelUUID, machineID, false, r.trace)
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to read machine, got error: %s", err))
		return
	}

	r.trace(fmt.Sprintf("read machine resource %q", machineID))

	data.Name = types.StringValue(machineName)
	data.ModelUUID = types.StringValue(modelUUID)
	data.MachineID = types.StringValue(machineID)
	data.Base = machine.Base
	data.Annotations = machine.Annotations
	// Here is ok to always set Hostname from the response because:
	// 1. if you set wait_for_hostname to true, this is correctly populated.
	// 2. if you set wait_for_hostname to false, you shouldn't use the hostname.
	// 3. if you import a machine, the hostname should have been already populated.
	//    It could happen that the hostname is set to an empty string during import, but unlikely because
	//    that means you've created a machine and then imported it immediately afterwards.
	data.Hostname = machine.Hostname
	data.Constraints = machine.Constraints
	data.InstanceID = machine.InstanceID
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)

	id := newMachineID(modelUUID, machineID, machineName)
	identity := machineResourceIdentityModel{
		ID: types.StringValue(id),
	}
	resp.Diagnostics.Append(resp.Identity.Set(ctx, identity)...)
}

// Update is called to update the state of the resource. Config, planned
// state, and prior state values should be read from the
// UpdateRequest and new state values set on the UpdateResponse.
func (r *machineResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state machineResourceModelV1
	// Read Terraform prior state data into the model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// TODO hml 28-Jul-2023
	// Delete the machine resource if it no longer exists in juju.

	// Check annotations
	if !state.Annotations.Equal(plan.Annotations) {
		resp.Diagnostics.Append(updateAnnotations(ctx, &r.client.Annotations, state.Annotations, plan.Annotations, state.ModelUUID.ValueString(), names.NewMachineTag(state.MachineID.ValueString()))...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	// Only the name, annotations, timeouts or placement can change in the
	// terraform data without forcing a replacement. Placement is never applied
	// back to Juju (it is a deployment-time directive), but it must be
	// persisted so an imported machine - whose placement is null in state -
	// converges to the configured value instead of showing a perpetual diff.
	if plan.Name.Equal(state.Name) && state.Annotations.Equal(plan.Annotations) && plan.Timeouts.Equal(state.Timeouts) && plan.Placement.Equal(state.Placement) {
		return
	}
	state.Name = plan.Name
	id := newMachineID(plan.ModelUUID.ValueString(), state.MachineID.ValueString(), plan.Name.ValueString())
	state.ID = types.StringValue(id)
	state.Annotations = plan.Annotations
	state.Timeouts = plan.Timeouts
	state.Placement = plan.Placement
	r.trace(fmt.Sprintf("update machine resource %q", plan.MachineID.ValueString()))

	// Save updated data into Terraform state
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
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
func (r *machineResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	// Prevent panic if the provider has not been configured.
	if r.client == nil {
		resp.Diagnostics.AddError(
			"Unconfigured HTTP Client",
			"Expected configured HTTP client. Please report this issue to the provider developers.",
		)
		return
	}

	var data machineResourceModelV1
	// Read Terraform prior state data into the model
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	modelUUID, machineID, _ := modelMachineIDAndName(data.ID.ValueString(), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	defer func() {
		r.trace(fmt.Sprintf("delete machine resource %q", machineID))
	}()

	if err := r.client.Applications.RemoveUnitsFromMachine(ctx, &juju.RemoveUnitsFromMachineInput{
		ModelUUID: modelUUID,
		MachineID: machineID,
	}); err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to remove units from machine %q before deletion, got error: %s", machineID, err))
		return
	}

	if err := r.client.Machines.DestroyMachine(ctx, &juju.DestroyMachineInput{
		ModelUUID: modelUUID,
		ID:        machineID,
	}); err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to remove units from machine %q before deletion, got error: %s", machineID, err))
		return
	}

	if err := r.client.Machines.DestroyMachine(ctx, &juju.DestroyMachineInput{
		ModelUUID: modelUUID,
		ID:        machineID,
	}); err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to delete machine, got error: %s", err))
		return
	}

	if err := wait.WaitForError(wait.WaitForErrorCfg[*juju.ReadMachineInput, *juju.ReadMachineResponse]{
		Context: ctx,
		GetData: r.client.Machines.ReadMachine,
		Logf:    r.trace,
		Input: &juju.ReadMachineInput{
			ModelUUID: modelUUID,
			ID:        machineID,
		},
		ExpectedErr:    juju.MachineNotFoundError,
		RetryAllErrors: true,
		RetryConf:      &wait.RetryConf{MaxDuration: r.config.DefaultDeleteTimeout},
	}); err != nil {
		errSummary := "Wait Error"
		errDetail := fmt.Sprintf("Timeout reached waiting for machine %q deletion, got error: %s.\n"+
			"Make sure no application units or containers are still running on the machine", machineID, err)
		if r.config.SkipFailedDeletion {
			resp.Diagnostics.AddWarning(
				errSummary,
				errDetail,
			)
		} else {
			resp.Diagnostics.AddError(
				errSummary,
				errDetail,
			)
		}
	}
}

// UpgradeState upgrades the state of the machine resource.
func (r *machineResource) UpgradeState(ctx context.Context) map[int64]resource.StateUpgrader {
	return map[int64]resource.StateUpgrader{
		0: {
			PriorSchema: machineV0Schema(ctx),
			StateUpgrader: func(ctx context.Context, req resource.UpgradeStateRequest, resp *resource.UpgradeStateResponse) {
				machineV0 := machineResourceModelV0{}
				resp.Diagnostics.Append(req.State.Get(ctx, &machineV0)...)

				if resp.Diagnostics.HasError() {
					return
				}

				modelUUID, err := r.client.Models.ModelUUID(ctx, machineV0.ModelName.ValueString(), "")
				if err != nil {
					resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to get model UUID for model %q, got error: %s", machineV0.ModelName.ValueString(), err))
					return
				}

				_, machineID, machineName := modelMachineIDAndName(machineV0.ID.ValueString(), &resp.Diagnostics)
				newID := newMachineID(modelUUID, machineID, machineName)
				machineV0.ID = types.StringValue(newID)

				upgradedStateData := machineResourceModelV1{
					ModelUUID: types.StringValue(modelUUID),
					machineResourceModel: machineResourceModel{
						machineResourceModelCommon: machineV0.machineResourceModelCommon,
						InstanceID:                 types.StringNull(),
						Timeouts: timeouts.Value{
							Object: types.ObjectNull(map[string]attr.Type{
								"create": types.StringType,
							}),
						},
					},
				}

				resp.Diagnostics.Append(resp.State.Set(ctx, upgradedStateData)...)
			},
		},
	}
}

// IdentitySchema defines the schema for the resource's identity, which is used during import operations to uniquely identify the resource.
func (r *machineResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identityschema.Schema{
		Attributes: map[string]identityschema.Attribute{
			"id": identityschema.StringAttribute{
				RequiredForImport: true,
			},
		},
	}
}

// ImportState is called when the provider must import the state of a resource instance. This method must return enough state so the Read method can properly refresh the full resource.
//
// If setting an attribute with the import identifier, it is recommended to use the ImportStatePassthroughWithIdentity() call in this method.
func (r *machineResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughWithIdentity(ctx, path.Root("id"), path.Root("id"), req, resp)
}

func (r *machineResource) trace(msg string, additionalFields ...map[string]interface{}) {
	if r.subCtx == nil {
		return
	}

	//SubsystemTrace(subCtx, "my-subsystem", "hello, world", map[string]interface{}{"foo": 123})
	// Output:
	// {"@level":"trace","@message":"hello, world","@module":"provider.my-subsystem","foo":123}
	tflog.SubsystemTrace(r.subCtx, LogResourceMachine, msg, additionalFields...)
}

func newMachineID(model_uuid, machine_id, machine_name string) string {
	return fmt.Sprintf("%s:%s:%s", model_uuid, machine_id, machine_name)
}

// placementRequiresReplacefunc decides whether a change to the placement
// directive should force the machine to be replaced.
//
// Placement is a deployment-time directive that Juju does not expose through
// its status API, so it cannot be read back during Read/Import. As a result an
// imported (or otherwise previously untracked) machine has a null placement in
// state. In that case we must not force replacement, otherwise importing a
// machine that was created with a placement directive would always propose
// destroying and recreating it (see issue #1149).
//
// The framework only calls this function on update, when the plan and state
// values differ (creation, destruction and no-op changes are filtered out
// beforehand). We therefore only need to suppress replacement when the prior
// state has no placement value to compare against.
func placementRequiresReplacefunc(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	// Imported or previously untracked machines have no placement recorded in
	// state. We cannot read the directive back from Juju to compare, so do not
	// force replacement.
	if req.StateValue.IsNull() {
		return
	}
	// Placement removed from the configuration: nothing to replace for.
	if req.ConfigValue.IsNull() {
		return
	}
	resp.RequiresReplace = true
}

// Machines can be imported using the format: `model_uuid:machine_id:machine_name`.
func modelMachineIDAndName(value string, diags *diag.Diagnostics) (string, string, string) {
	id := strings.Split(value, ":")
	//If importing with an incorrect ID we need to catch and provide a user-friendly error
	if len(id) != 3 {
		diags.AddError("Malformed ID", fmt.Sprintf("unable to parse model UUID, machine id, and machine name from provided ID: %q", value))
		return "", "", ""
	}
	return id[0], id[1], id[2]
}

type annotationSetter interface {
	SetAnnotations(ctx context.Context, input *juju.SetAnnotationsInput) error
}

// updateAnnotations takes the state and the plan, and performs the necessary
// steps to propagate the changes to juju.
func updateAnnotations(ctx context.Context, client annotationSetter, stateAnnotations types.Map, planAnnotations types.Map, modelUUID string, entityTag names.Tag) diag.Diagnostics {
	diagnostics := diag.Diagnostics{}

	var annotationsState map[string]string
	diagnostics.Append(stateAnnotations.ElementsAs(ctx, &annotationsState, false)...)
	if diagnostics.HasError() {
		return diagnostics
	}
	var annotationsPlan map[string]string
	diagnostics.Append(planAnnotations.ElementsAs(ctx, &annotationsPlan, false)...)
	if diagnostics.HasError() {
		return diagnostics
	}
	// when the plan is empty this map is nil, instead of being initialized with 0 items.
	if annotationsPlan == nil {
		annotationsPlan = make(map[string]string, 0)
	}
	// set the value of removed fields to "" in the plan to unset the value
	for k := range annotationsState {
		if _, ok := annotationsPlan[k]; !ok {
			annotationsPlan[k] = ""
		}
	}

	err := client.SetAnnotations(ctx, &juju.SetAnnotationsInput{
		ModelUUID:   modelUUID,
		Annotations: annotationsPlan,
		EntityTag:   entityTag,
	})
	if err != nil {
		diagnostics.AddError("Client Error", fmt.Sprintf("Unable to set annotations for model %q, got error: %s", modelUUID, err))
		return diagnostics
	}
	return diagnostics
}

// assertHostnamePopulated asserts the hostname is populated in the machine response.
// Otherwise it returns a retry error to wait for the hostname to be set.
func assertHostnamePopulated(respFromAPI *juju.ReadMachineResponse) error {
	if respFromAPI.Hostname == "" {
		return juju.NewRetryReadError("waiting for hostname to be set on machine")
	}
	return nil
}

// assertInstanceIDPopulated asserts the provider-specific instance ID is populated in the machine response.
// Otherwise it returns a retry error to wait for the instance ID to be set.
func assertInstanceIDPopulated(respFromAPI *juju.ReadMachineResponse) error {
	if respFromAPI.InstanceID == "" || respFromAPI.InstanceID == "pending" {
		return juju.NewRetryReadError("waiting for instance ID to be set on machine")
	}
	return nil
}

// assertMachineRunning asserts that the machine is in the running state, otherwise it returns a retry error.
// This is important when using the placement directive in juju_application resource - to deploy an application
// or validate against the operating system specified for the application Juju must know the operating system to use.
// For actual machines that information is not available until it reaches the "running" state.
func assertMachineRunning(respFromAPI *juju.ReadMachineResponse) error {
	if respFromAPI.Status != status.Running.String() {
		return juju.NewRetryReadError("waiting for machine to be in running state")
	}
	return nil
}

// machineV0Schema is the schema for version 0 of the machine resource.
// It is used to upgrade the state of the resource when the schema version changes.
func machineV0Schema(ctx context.Context) *schema.Schema {
	return &schema.Schema{
		Attributes: map[string]schema.Attribute{
			"annotations": schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
			},
			"name": schema.StringAttribute{
				Optional: true,
				Computed: true,
			},
			"model": schema.StringAttribute{
				Required: true,
			},
			"constraints": schema.StringAttribute{
				CustomType: CustomConstraintsType{},
				Optional:   true,
			},
			"disks": schema.StringAttribute{
				Optional: true,
			},
			"base": schema.StringAttribute{
				Optional: true,
				Computed: true,
			},
			"series": schema.StringAttribute{
				Optional: true,
				Computed: true,
			},
			"placement": schema.StringAttribute{
				Optional: true,
			},
			"machine_id": schema.StringAttribute{
				Computed: true,
				Optional: false,
				Required: false,
			},
			"ssh_address": schema.StringAttribute{
				Optional: true,
			},
			"public_key_file": schema.StringAttribute{
				Optional: true,
			},
			"private_key_file": schema.StringAttribute{
				Optional: true,
			},
			"hostname": schema.StringAttribute{
				Computed: true,
			},
			"wait_for_hostname": schema.BoolAttribute{
				Optional: true,
			},
			"id": schema.StringAttribute{
				Computed: true,
			},
		},
	}
}
