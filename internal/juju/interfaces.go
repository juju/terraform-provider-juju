// Copyright 2024 Canonical Ltd.
// Licensed under the AGPLv3, see LICENCE file for details.

package juju

import (
	"context"
	"io"

	jaasparams "github.com/canonical/jimm-go-sdk/v4/api/params"
	"github.com/juju/juju/api"
	apiapplication "github.com/juju/juju/api/client/application"
	apiclient "github.com/juju/juju/api/client/client"
	apiresources "github.com/juju/juju/api/client/resources"
	apisecrets "github.com/juju/juju/api/client/secrets"
	apicommoncharm "github.com/juju/juju/api/common/charm"
	jujucloud "github.com/juju/juju/cloud"
	"github.com/juju/juju/core/constraints"
	"github.com/juju/juju/core/model"
	"github.com/juju/juju/core/resource"
	"github.com/juju/juju/core/secrets"
	"github.com/juju/juju/core/semversion"
	"github.com/juju/juju/domain/deployment/charm"
	"github.com/juju/juju/rpc/params"
	"github.com/juju/names/v6"
	jujussh "github.com/juju/utils/v4/ssh"
)

// SharedClient defines the set of methods that the provider's shared client must implement.
type SharedClient interface {
	// GetControllerVersion returns the version of the controller that the client is connected to.
	GetControllerVersion(context.Context) (semversion.Number, error)

	// IsJAAS reports whether the configured controller is JIMM/JAAS-backed.
	IsJAAS(context.Context, bool) bool

	// GetUser returns the name of the currently authenticated user.
	GetUser() string

	// AddModel adds a model to the cache of model data. If any of the required
	// pieces of data are empty, nothing is added to the cache of model data. If the UUID
	// already exists in the cache, do nothing.
	AddModel(modelName, modelOwner, modelUUID string, modelType model.ModelType)

	// GetConnection returns a juju connection for use creating juju
	// api clients. A model UUID can optionally be provided to connect
	// to a specific model.
	GetConnection(ctx context.Context, modelUUID *string) (api.Connection, error)

	// GetOfferingControllerConn returns a connection to a controller
	// specified in the offering_controllers configuration.
	GetOfferingControllerConn(ctx context.Context, name string) (api.Connection, error)

	// AddOfferingController adds an offering controller configuration
	// to the sharedClient.
	AddOfferingController(ctx context.Context, name string, conf ControllerConfiguration) error

	// IsOfferingController returns true if the given controller name is of one of the
	// added offering controllers.
	IsOfferingController(name string) bool

	// ModelType returns the model type for the provided modelUUID from
	// the cache of model data.
	ModelType(ctx context.Context, modelUUID string) (model.ModelType, error)

	// ModelOwnerAndName returns the owner and name of the model identified by its UUID.
	ModelOwnerAndName(ctx context.Context, modelUUID string) (string, string, error)

	// ModelStatus returns the status of the model identified by its UUID.
	ModelStatus(ctx context.Context, modelUUID string, conn api.Connection) (*params.FullStatus, error)

	// RemoveModel deletes the model with the given UUID from the cache of
	// model data.
	RemoveModel(modelUUID string)

	// ModelUUID returns a model's UUID based on the model name and owner.
	// The owner is optional but recommended.
	ModelUUID(ctx context.Context, modelName, modelOwner string) (string, error)

	Debugf(msg string, additionalFields ...map[string]interface{})
	Errorf(err error, msg string)
	Tracef(msg string, additionalFields ...map[string]interface{})
	Warnf(msg string, additionalFields ...map[string]interface{})

	JujuLogger() *jujuLoggerShim
}

// ClientAPIClient defines the subset of client API methods used by the provider.
type ClientAPIClient interface {
	Status(ctx context.Context, args *apiclient.StatusArgs) (*params.FullStatus, error)
}

// ApplicationAPIClient defines the subset of application API methods used by the provider.
type ApplicationAPIClient interface {
	AddUnits(ctx context.Context, args apiapplication.AddUnitsParams) ([]string, error)
	ApplicationsInfo(ctx context.Context, applications []names.ApplicationTag) ([]params.ApplicationInfoResult, error)
	BestAPIVersion() int
	Deploy(ctx context.Context, args apiapplication.DeployArgs) error
	DestroyUnits(ctx context.Context, in apiapplication.DestroyUnitsParams) ([]params.DestroyUnitResult, error)
	DeployFromRepository(ctx context.Context, arg apiapplication.DeployFromRepositoryArg) (apiapplication.DeployInfo, []apiapplication.PendingResourceUpload, []error)
	DestroyApplications(ctx context.Context, in apiapplication.DestroyApplicationsParams) ([]params.DestroyApplicationResult, error)
	Expose(ctx context.Context, application string, exposedEndpoints map[string]params.ExposedEndpoint) error
	Get(ctx context.Context, application string) (*params.ApplicationGetResults, error)
	GetApplicationStorage(applicationName string) (apiapplication.ApplicationStorageInfo, error)
	GetCharmURLOrigin(ctx context.Context, applicationName string) (*charm.URL, apicommoncharm.Origin, error)
	GetConstraints(ctx context.Context, applications ...string) ([]constraints.Value, error)
	MergeBindings(ctx context.Context, req params.ApplicationMergeBindingsArgs) error
	ScaleApplication(ctx context.Context, in apiapplication.ScaleApplicationParams) (params.ScaleApplicationResult, error)
	SetCharm(ctx context.Context, cfg apiapplication.SetCharmConfig) error
	SetConfig(ctx context.Context, application, configYAML string, config map[string]string) error
	UnsetApplicationConfig(ctx context.Context, application string, keys []string) error
	SetConstraints(ctx context.Context, application string, constraints constraints.Value) error
	Unexpose(ctx context.Context, application string, endpoints []string) error
	UpdateApplicationStorage(applicationStorageUpdate apiapplication.ApplicationStorageUpdate) error
}

// ModelConfigAPIClient defines the subset of model config API methods used by the provider.
type ModelConfigAPIClient interface {
	ModelGet(ctx context.Context) (map[string]interface{}, error)
}

// ResourceAPIClient defines the subset of resource API methods used by the provider.
type ResourceAPIClient interface {
	AddPendingResources(ctx context.Context, args apiresources.AddPendingResourcesArgs) ([]string, error)
	ListResources(ctx context.Context, applications []string) ([]resource.ApplicationResources, error)
	Upload(ctx context.Context, application, name, filename, pendingID string, reader io.ReadSeeker) error
	UploadPendingResource(ctx context.Context, args apiresources.UploadPendingResourceArgs) (string, error)
}

// SecretAPIClient defines the subset of secret API methods used by the provider.
type SecretAPIClient interface {
	CreateSecret(ctx context.Context, name, description string, data map[string]string) (string, error)
	ListSecrets(ctx context.Context, reveal bool, filter secrets.Filter) ([]apisecrets.SecretDetails, error)
	UpdateSecret(
		ctx context.Context, uri *secrets.URI, name string, autoPrune *bool,
		newName string, description string, data map[string]string,
	) error
	RemoveSecret(ctx context.Context, uri *secrets.URI, name string, revision *int) error
	GrantSecret(ctx context.Context, uri *secrets.URI, name string, apps []string) ([]error, error)
	RevokeSecret(ctx context.Context, uri *secrets.URI, name string, apps []string) ([]error, error)
}

// SSHKeyManagerClient defines the subset of key manager API methods used by the provider.
type SSHKeyManagerClient interface {
	AddKeys(context.Context, string, ...string) ([]params.ErrorResult, error)
	DeleteKeys(context.Context, string, ...string) ([]params.ErrorResult, error)
	ListKeys(context.Context, jujussh.ListMode, ...string) ([]params.StringsResult, error)
}

// JaasAPIClient defines the set of methods that the JAAS API provides.
type JaasAPIClient interface {
	AddModelToController(ctx context.Context, req *jaasparams.AddModelToControllerRequest) (params.ModelInfo, error)
	AddCloudToController(ctx context.Context, req *jaasparams.AddCloudToControllerRequest) error
	RemoveCloudFromController(ctx context.Context, req *jaasparams.RemoveCloudFromControllerRequest) error
	AddController(ctx context.Context, req *jaasparams.AddControllerRequest) (jaasparams.ControllerInfo, error)
	ListControllers(ctx context.Context) ([]jaasparams.ControllerInfo, error)
	FilterControllers(ctx context.Context, req *jaasparams.ListControllersRequest) ([]jaasparams.ControllerInfo, error)
	RemoveController(ctx context.Context, req *jaasparams.RemoveControllerRequest) (jaasparams.ControllerInfo, error)
	ListRelationshipTuples(ctx context.Context, req *jaasparams.ListRelationshipTuplesRequest) (*jaasparams.ListRelationshipTuplesResponse, error)
	AddRelation(ctx context.Context, req *jaasparams.AddRelationRequest) error
	RemoveRelation(ctx context.Context, req *jaasparams.RemoveRelationRequest) error
	AddGroup(ctx context.Context, req *jaasparams.AddGroupRequest) (jaasparams.AddGroupResponse, error)
	GetGroup(ctx context.Context, req *jaasparams.GetGroupRequest) (jaasparams.GetGroupResponse, error)
	RenameGroup(ctx context.Context, req *jaasparams.RenameGroupRequest) error
	RemoveGroup(ctx context.Context, req *jaasparams.RemoveGroupRequest) error
	AddRole(ctx context.Context, req *jaasparams.AddRoleRequest) (jaasparams.AddRoleResponse, error)
	GetRole(ctx context.Context, req *jaasparams.GetRoleRequest) (jaasparams.GetRoleResponse, error)
	RenameRole(ctx context.Context, req *jaasparams.RenameRoleRequest) error
	RemoveRole(ctx context.Context, req *jaasparams.RemoveRoleRequest) error
}

// CloudAPIClient defines the methods the Juju API client provides for clouds.
type CloudAPIClient interface {
	AddCloud(ctx context.Context, cloud jujucloud.Cloud, force bool) error
	Cloud(ctx context.Context, tag names.CloudTag) (jujucloud.Cloud, error)
	Clouds(ctx context.Context) (map[names.CloudTag]jujucloud.Cloud, error)
	UpdateCloud(ctx context.Context, cloud jujucloud.Cloud) error
	RemoveCloud(ctx context.Context, cloud string) error
	AddCredential(ctx context.Context, cloud string, credential jujucloud.Credential) error
	UserCredentials(ctx context.Context, user names.UserTag, cloud names.CloudTag) ([]names.CloudCredentialTag, error)
}

// SpacesAPIClient defines the methods the Juju API client provides for spaces.
type SpacesAPIClient interface {
	CreateSpace(ctx context.Context, name string, cidrs []string, public bool) error
	ShowSpace(ctx context.Context, name string) (params.ShowSpaceResult, error)
	ListSpaces(ctx context.Context) ([]params.Space, error)
	RemoveSpace(ctx context.Context, name string, force bool, dryRun bool) (params.RemoveSpaceResult, error)
	MoveSubnets(ctx context.Context, space names.SpaceTag, subnets []names.SubnetTag, force bool) (params.MoveSubnetsResult, error)
}

// SubnetsAPIClient defines the methods the Juju API client provides for subnets.
type SubnetsAPIClient interface {
	ListSubnets(ctx context.Context, spaceTag *names.SpaceTag, zone string) ([]params.Subnet, error)
	SubnetsByCIDR(ctx context.Context, cidrs []string) ([]params.SubnetsResult, error)
}

// AnnotationsAPIClient defines the set of methods that the Annotations API provides.
type AnnotationsAPIClient interface {
	Get(ctx context.Context, tags []string) ([]params.AnnotationsGetResult, error)
	Set(ctx context.Context, annotations map[string]map[string]string) ([]params.ErrorResult, error)
}
