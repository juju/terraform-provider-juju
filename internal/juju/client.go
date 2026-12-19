// Copyright 2023 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package juju

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	jaasApi "github.com/canonical/jimm-go-sdk/v3/api"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/juju/clock"
	"github.com/juju/errors"
	"github.com/juju/juju/api"
	apiclient "github.com/juju/juju/api/client/client"
	"github.com/juju/juju/api/client/modelmanager"
	"github.com/juju/juju/api/connector"
	proxy "github.com/juju/juju/api/proxy/config"
	"github.com/juju/juju/core/logger"
	"github.com/juju/juju/core/model"
	"github.com/juju/juju/core/semversion"
	"github.com/juju/juju/rpc/params"
	"github.com/juju/names/v5"
	proxyutils "github.com/juju/proxy"
	"github.com/juju/retry"
	"github.com/juju/utils/cache"
)

const (
	// PrefixCloud is the resource identifier prefix for clouds.
	PrefixCloud = "cloud-"
	// PrefixModel is the resource identifier prefix for models.
	PrefixModel = "model-"
	// PrefixCharm is the resource identifier prefix for charms.
	PrefixCharm = "charm-"
	// PrefixUser is the resource identifier prefix for users.
	PrefixUser = "user-"
	// PrefixMachine is the resource identifier prefix for machines.
	PrefixMachine = "machine-"
	// PrefixApplication is the resource identifier prefix for applications.
	PrefixApplication = "application-"
	// PrefixStorage is the resource identifier prefix for storage entities.
	PrefixStorage = "storage-"
	// UnspecifiedRevision indicates that no revision was provided.
	UnspecifiedRevision = -1
	customTimeoutKey    = "JUJU_CONNECTION_TIMEOUT"
	connectionTimeout   = 30 * time.Second
	// connectRetryAttempts is how many times opening an API connection is tried
	// when an attempt times out. Each attempt is bounded by the connection timeout,
	// so an unreachable controller still fails after a few attempts.
	connectRetryAttempts                 = 3
	connectRetryDelay                    = 1 * time.Second
	serviceAccountSuffix                 = "@serviceaccount"
	defaultModelStatusCacheInterval      = 5 * time.Second
	defaultModelStatusCacheRetryInterval = defaultModelStatusCacheInterval / 2
	// ReadModelDefaultInterval is the default polling interval for model reads.
	ReadModelDefaultInterval = defaultModelStatusCacheInterval / 2
)

// ControllerConfiguration contains controller connection settings.
type ControllerConfiguration struct {
	ControllerAddresses []string
	Username            string
	Password            string
	CACert              string
	ClientID            string
	ClientSecret        string
	IsLazyInstanciated  bool
}

// Client holds the various juju api clients used to interact with the juju controller.
type Client struct {
	Applications   applicationsClient
	Machines       *machinesClient
	Clouds         cloudsClient
	Credentials    credentialsClient
	Integrations   integrationsClient
	Models         modelsClient
	Offers         offersClient
	SSHKeys        sshKeysClient
	Users          usersClient
	Secrets        secretsClient
	Jaas           jaasClient
	Annotations    annotationsClient
	Storage        storageClient
	Spaces         spacesClient
	Subnets        subnetsClient
	Actions        actionsClient
	SecretBackends secretBackendsClient

	isJAAS func() bool
	// IsLazyInstantiated indicates whether the client is lazily instantiated.
	// If true, the client will not attempt to connect to the controller until a method is called
	// that requires a connection.
	IsLazyInstantiated bool
	username           string
}

// Config holds configuration options for the Juju provider.
type Config struct {
	// SkipFailedDeletion indicates whether the provider should issue warnings
	// instead of errors and continue on failed deletions.
	//
	// This config acts as an escape hatch for scenarios where bugs exist in Juju that prevent
	// a resource from being deleted. If set, the resource is removed from state but might
	// leave dangling resources in the Juju controller left for the user to clean up.
	// This avoids making the user manipulate Terraform state manually to get rid of the resource.
	SkipFailedDeletion bool

	// ControllerMode indicates whether the provider is operating in controller mode.
	ControllerMode bool

	// DefaultCreateTimeout is the default maximum duration to wait for
	// resources to become ready after creation. A zero value means the
	// built-in default of the wait package is used.
	DefaultCreateTimeout time.Duration

	// DefaultUpdateTimeout is the default maximum duration to wait for
	// resources to become ready after an update. A zero value means the
	// built-in default of the wait package is used.
	DefaultUpdateTimeout time.Duration

	// DefaultDeleteTimeout is the default maximum duration to wait for
	// resources to be deleted. A zero value means the built-in default of
	// the wait package is used.
	DefaultDeleteTimeout time.Duration

	// DefaultReadTimeout is the default maximum duration to wait for data
	// source reads (e.g. polling for machine IP addresses or action
	// results). A zero value means the built-in default of the wait
	// package is used.
	DefaultReadTimeout time.Duration
}

// ProviderData holds data provided to resources and data sources.
//
// It holds the Juju client and other configuration options.
type ProviderData struct {
	Client *Client
	Config Config
}

// ConnectionRefusedError is a global variable that can be used to check
// if an error is a connectionRefusedError. This is useful for retry logic
// where you want to retry on connection refused errors.
var ConnectionRefusedError = errors.ConstError("connection refused")

// IsJAAS returns a boolean to indicate whether the controller configured is a JAAS controller.
// JAAS controllers offer additional functionality for permission management.
func (c Client) IsJAAS() bool {
	return c.isJAAS()
}

// Username returns the username specified in the Juju provider or, if specified, the
// service account username.
func (c Client) Username() string {
	return c.username
}

type jujuModel struct {
	name      string
	owner     string
	modelType model.ModelType
}

func (j jujuModel) String() string {
	return fmt.Sprintf("uuid(%s) type(%s)", j.name, j.modelType.String())
}

type sharedClient struct {
	controllerConfig ControllerConfiguration

	modelCacheOnce sync.Once
	modelUUIDcache map[string]jujuModel
	modelUUIDmu    sync.Mutex

	modelStatusCache *cache.Cache

	// subCtx is the context created with the new tflog subsystem for applications.
	subCtx context.Context

	checkJAASOnce sync.Once
	isJAAS        bool

	offeringControllerConfigs map[string]ControllerConfiguration
}

// NewClient returns a client which can talk to the juju controller
// represented by controllerConfig. A context is required for logging in the
// terraform framework.
func NewClient(ctx context.Context, config ControllerConfiguration) (*Client, error) {
	if ctx == nil {
		return nil, errors.NotValidf("missing context")
	}
	sc := &sharedClient{
		controllerConfig:          config,
		modelUUIDcache:            make(map[string]jujuModel),
		modelStatusCache:          cache.New(defaultModelStatusCacheInterval),
		subCtx:                    tflog.NewSubsystem(ctx, LogJujuClient),
		offeringControllerConfigs: map[string]ControllerConfiguration{},
	}
	// Client ID and secret are only set when connecting to JAAS. Use this as a fallback
	// value if connecting to the controller fails.
	defaultJAASCheck := config.ClientID != "" && config.ClientSecret != ""

	user := config.Username
	if config.ClientID != "" && !strings.HasSuffix(config.ClientID, serviceAccountSuffix) {
		user = fmt.Sprintf("%s%s", config.ClientID, serviceAccountSuffix)
	}

	// Determining whether the controller is JAAS requires an API call. Defer
	// that check when the provider was configured for lazy API initialization.
	isJAAS := defaultJAASCheck
	if !config.IsLazyInstanciated {
		isJAAS = sc.IsJAAS(ctx, defaultJAASCheck)
	}

	return &Client{
		Applications:       *newApplicationClient(sc),
		Clouds:             *newCloudsClient(sc, isJAAS),
		Credentials:        *newCredentialsClient(sc),
		Integrations:       *newIntegrationsClient(sc),
		Machines:           newMachinesClient(sc),
		Models:             *newModelsClient(sc, isJAAS),
		Offers:             *newOffersClient(sc),
		SSHKeys:            *newSSHKeysClient(sc),
		Users:              *newUsersClient(sc),
		Secrets:            *newSecretsClient(sc),
		Jaas:               *newJaasClient(sc),
		Annotations:        *newAnnotationsClient(sc),
		Storage:            *newStorageClient(sc),
		Spaces:             *newSpacesClient(sc),
		Subnets:            *newSubnetsClient(sc),
		Actions:            *newActionsClient(sc),
		SecretBackends:     *newSecretBackendsClient(sc),
		IsLazyInstantiated: config.IsLazyInstanciated,
		isJAAS:             func() bool { return sc.IsJAAS(ctx, defaultJAASCheck) },
		username:           user,
	}, nil
}

// GetControllerVersion returns the version of the controller that the client is connected to.
func (sc *sharedClient) GetControllerVersion(ctx context.Context) (semversion.Number, error) {
	conn, err := sc.GetConnection(ctx, nil)
	if err != nil {
		return semversion.Number{}, err
	}
	defer func() { _ = conn.Close() }()
	v, ok := conn.ServerVersion()
	if !ok {
		return semversion.Number{}, errors.New("failed to get controller version")
	}
	return v, nil
}

// SetProxy sets the default HTTP transport to use the proxy configuration detected by the juju proxyutils package.
// It's the way the Juju client gets the proxy configuration from env vars like HTTP_PROXY, HTTPS_PROXY etc.
func SetProxy() error {
	// Set the default transport to use the in-process proxy
	// configuration.
	if err := proxy.DefaultConfig.Set(proxyutils.DetectProxies()); err != nil {
		return errors.Trace(err)
	}
	if err := proxy.DefaultConfig.InstallInDefaultTransport(); err != nil {
		return errors.Trace(err)
	}
	return nil
}

// IsJAAS checks if the controller is a JAAS controller.
// It does this by checking whether a JIMM specific call can be made.
// The method accepts a default value and doesn't return an error
// because callers are not expected to fail if they can't determine
// whether they are connecting to JAAS.
//
// IsJAAS uses a synchronisation object to only perform the check once and return the same result.
func (sc *sharedClient) IsJAAS(ctx context.Context, defaultVal bool) bool {
	sc.checkJAASOnce.Do(func() {
		sc.isJAAS = defaultVal
		conn, err := sc.GetConnection(ctx, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		jc := jaasApi.NewClient(JaasConnShim{conn})
		_, err = jc.ListControllers()
		if err == nil {
			sc.isJAAS = true
			return
		}
	})
	return sc.isJAAS
}

func getConnectionTimeout() time.Duration {
	if timeout, ok := os.LookupEnv(customTimeoutKey); ok {
		if t, err := strconv.Atoi(timeout); err == nil && t > 0 {
			return time.Duration(t) * time.Second
		}
		tflog.Warn(context.Background(), "Invalid JUJU_CONNECTION_TIMEOUT value, using default", map[string]interface{}{
			"JUJU_CONNECTION_TIMEOUT": timeout,
			"default":                 connectionTimeout,
		})
	}
	return connectionTimeout
}

// GetOfferingControllerConn returns a connection to a controller
// specified in the offering_controllers configuration.
func (sc *sharedClient) GetOfferingControllerConn(ctx context.Context, name string) (api.Connection, error) {
	controllerConfig, ok := sc.offeringControllerConfigs[name]
	if !ok {
		return nil, errors.NotFoundf("offering controller configuration for %q", name)
	}
	return sc.connect(ctx, connector.SimpleConfig{
		ControllerAddresses: controllerConfig.ControllerAddresses,
		Username:            controllerConfig.Username,
		Password:            controllerConfig.Password,
		CACert:              controllerConfig.CACert,
		ClientID:            controllerConfig.ClientID,
		ClientSecret:        controllerConfig.ClientSecret,
	})
}

// AddOfferingController adds an offering controller configuration
// to the sharedClient.
func (sc *sharedClient) AddOfferingController(ctx context.Context, name string, conf ControllerConfiguration) error {
	sc.offeringControllerConfigs[name] = conf
	return nil
}

// IsOfferingController returns true if the given controller name is of one of the
// added offering controllers.
func (sc *sharedClient) IsOfferingController(name string) bool {
	_, ok := sc.offeringControllerConfigs[name]
	return ok
}

// GetUser returns the username of the user connecting to the Juju controller.
func (sc *sharedClient) GetUser() string {
	if sc.isJAAS {
		return sc.controllerConfig.ClientID
	}
	return sc.controllerConfig.Username
}

// GetConnection returns a juju connection for use creating juju
// api clients. A model UUID can optionally be provided to connect
// to a specific model.
func (sc *sharedClient) GetConnection(ctx context.Context, modelUUID *string) (api.Connection, error) {
	var modelUUIDStr string
	if modelUUID != nil {
		modelUUIDStr = *modelUUID
	}

	conn, err := sc.connect(ctx, connector.SimpleConfig{
		ControllerAddresses: sc.controllerConfig.ControllerAddresses,
		Username:            sc.controllerConfig.Username,
		Password:            sc.controllerConfig.Password,
		ClientID:            sc.controllerConfig.ClientID,
		ClientSecret:        sc.controllerConfig.ClientSecret,
		CACert:              sc.controllerConfig.CACert,
		ModelUUID:           modelUUIDStr,
	})
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func (sc *sharedClient) connect(ctx context.Context, conf connector.SimpleConfig) (api.Connection, error) {
	dialOptions := func(do *api.DialOpts) {
		//this is set as a const above, in case we need to use it elsewhere to manage connection timings
		do.Timeout = getConnectionTimeout()
		//default is 2 seconds, as we are changing the overall timeout it makes sense to reduce this as well
		do.RetryDelay = 1 * time.Second
	}

	connr, err := connector.NewSimple(conf, dialOptions)
	if err != nil {
		return nil, err
	}

	conn, err := connectWithRetry(ctx, func(ctx context.Context) (api.Connection, error) {
		return connr.Connect(ctx)
	}, clock.WallClock, connectRetryDelay, sc.Warnf)
	if err != nil {
		sc.Errorf(err, "connection not established")
		return nil, err
	}
	return conn, nil
}

// connectWithRetry opens an API connection, retrying when an attempt fails with
// api.ConnectionOpenTimedOut. A single transient stall while dialling or logging
// in should not fail a whole terraform apply. Any other error is returned at once.
func connectWithRetry(
	ctx context.Context,
	connect func(context.Context) (api.Connection, error),
	clk clock.Clock,
	delay time.Duration,
	warnf func(msg string, additionalFields ...map[string]interface{}),
) (api.Connection, error) {
	var conn api.Connection
	err := retry.Call(retry.CallArgs{
		Func: func() error {
			var err error
			conn, err = connect(ctx)
			return err
		},
		IsFatalError: func(err error) bool {
			return !errors.Is(err, api.ConnectionOpenTimedOut)
		},
		NotifyFunc: func(lastError error, attempt int) {
			warnf("API connection open timed out", map[string]interface{}{
				"attempt":      attempt,
				"max_attempts": connectRetryAttempts,
				"error":        lastError.Error(),
			})
		},
		Attempts: connectRetryAttempts,
		Delay:    delay,
		Clock:    clk,
		Stop:     ctx.Done(),
	})
	if err != nil {
		// retry.LastError only understands the retry library's own wrapper
		// errors; a fatal error is returned as-is, so only unwrap the wrappers.
		if retry.IsAttemptsExceeded(err) || retry.IsRetryStopped(err) || retry.IsDurationExceeded(err) {
			err = retry.LastError(err)
		}
		return nil, err
	}
	return conn, nil
}

// initializeModelCache is a helper function to ensure that the model cache is filled at
// least once. It should be called before accessing the model cache to ensure that
// the cache is populated with model data.
func (sc *sharedClient) initializeModelCache(ctx context.Context) {
	sc.modelCacheOnce.Do(func() {
		if err := sc.fillModelCache(ctx); err != nil {
			// Log the error and continue
			sc.Errorf(err, "failed to do initial fill of the model cache")
		}
	})
}

// ModelOwnerAndName returns the owner and name of the model identified by its UUID.
func (sc *sharedClient) ModelOwnerAndName(ctx context.Context, modelUUID string) (owner, name string, err error) {
	sc.modelUUIDmu.Lock()
	defer sc.modelUUIDmu.Unlock()

	sc.initializeModelCache(ctx)
	modelInfo, ok := sc.modelUUIDcache[modelUUID]
	if !ok {
		return "", "", errors.NotFoundf("model %q", modelUUID)
	}
	return modelInfo.owner, modelInfo.name, nil
}

// ModelUUID returns the model uuid for the requested model name and owner.
// The owner is optional: when empty, the first model matching the name is
// returned, which is ambiguous if several owners share the name.
func (sc *sharedClient) ModelUUID(ctx context.Context, modelName, modelOwner string) (string, error) {
	sc.modelUUIDmu.Lock()
	defer sc.modelUUIDmu.Unlock()

	sc.initializeModelCache(ctx)

	if modelOwner != "" {
		sc.Tracef(fmt.Sprintf("ModelUUID cache looking for %q owned by %q", modelName, modelOwner))
	} else {
		sc.Tracef(fmt.Sprintf("ModelUUID cache looking for %q with no owner specified", modelName))
	}
	for uuid, m := range sc.modelUUIDcache {
		if m.name == modelName {
			if modelOwner == "" {
				sc.Tracef(fmt.Sprintf("Found uuid for %q in cache", modelName))
				return uuid, nil
			}
			if modelOwner == m.owner {
				sc.Tracef(fmt.Sprintf("Found uuid for %q owned by %q in cache", modelName, modelOwner))
				return uuid, nil
			}
		}
	}
	return "", errors.NotFoundf("model %q with owner %s", modelName, modelOwner)
}

// fillModelCache checks with the juju controller for all
// models and puts the relevant data in the model info cache.
// Callers are expected to hold the modelUUIDmu lock.
func (sc *sharedClient) fillModelCache(ctx context.Context) error {
	conn, err := sc.GetConnection(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	client := modelmanager.NewClient(conn)

	// Calling ListModelSummaries because other Model endpoints require
	// the UUID, here we're trying to get the model UUID for other calls.
	modelSummaries, err := client.ListModelSummaries(ctx, conn.AuthTag().Id(), false)
	if err != nil {
		return err
	}
	for _, modelSummary := range modelSummaries {
		modelWithUUID := jujuModel{
			name:      modelSummary.Name,
			modelType: modelSummary.Type,
			owner:     modelSummary.Qualifier.String(),
		}
		sc.modelUUIDcache[modelSummary.UUID] = modelWithUUID
	}
	return nil
}

// ModelType returns the model type for the provided modelUUID from
// the cache of model data.
func (sc *sharedClient) ModelType(ctx context.Context, modelUUID string) (model.ModelType, error) {
	sc.modelUUIDmu.Lock()
	defer sc.modelUUIDmu.Unlock()
	sc.initializeModelCache(ctx)
	if !names.IsValidModel(modelUUID) {
		return "", errors.NotValidf("modelUUID %q is not a valid model UUID", modelUUID)
	}
	if modelWithUUID, ok := sc.modelUUIDcache[modelUUID]; ok {
		return modelWithUUID.modelType, nil
	}
	return "", errors.NotFoundf("type for model %q", modelUUID)
}

// RemoveModel deletes the model with the given UUID from the cache of
// model data.
func (sc *sharedClient) RemoveModel(modelUUID string) {
	sc.modelUUIDmu.Lock()
	delete(sc.modelUUIDcache, modelUUID)
	sc.modelUUIDmu.Unlock()
}

// AddModel adds a model to the cache of model data. If any of the required
// pieces of data are empty, nothing is added to the cache of model data. If the UUID
// already exists in the cache, do nothing.
func (sc *sharedClient) AddModel(modelName, modelOwner, modelUUID string, modelType model.ModelType) {
	if modelName == "" || !names.IsValidModel(modelUUID) || modelType.String() == "" {
		sc.Tracef("Missing data, failed to add to the cache.", map[string]interface{}{
			"modelName": modelName, "modelUUID": modelUUID, "modelType": modelType.String(),
		})
		return
	}

	sc.modelUUIDmu.Lock()
	defer sc.modelUUIDmu.Unlock()
	if m, ok := sc.modelUUIDcache[modelUUID]; ok {
		sc.Warnf("Attempting to add an existing model to the cache.", map[string]interface{}{
			"existing model in cache": m, "new modelName": modelName, "new modelUUID": modelUUID,
			"new modelType": modelType.String(),
		})
		return
	}
	sc.modelUUIDcache[modelUUID] = jujuModel{
		name:      modelName,
		owner:     modelOwner,
		modelType: modelType,
	}
}

func (sc *sharedClient) getModelStatusFunc(ctx context.Context, uuid string, conn api.Connection) func() (interface{}, error) {
	return func() (interface{}, error) {
		var err error
		if conn == nil {
			conn, err = sc.GetConnection(ctx, &uuid)
			if err != nil {
				return nil, err
			}
		}

		client := apiclient.NewClient(conn, sc.JujuLogger())
		status, err := client.Status(ctx, nil)
		if err != nil {
			return nil, err
		}

		return status, nil
	}
}

// ModelStatus returns the status of the model identified by its UUID.
func (sc *sharedClient) ModelStatus(ctx context.Context, modelUUID string, conn api.Connection) (*params.FullStatus, error) {
	status, err := sc.modelStatusCache.Get(modelUUID, sc.getModelStatusFunc(ctx, modelUUID, conn))
	if err != nil {
		return nil, err
	}

	modelStatus, ok := status.(*params.FullStatus)
	if !ok {
		return nil, errors.Errorf("model status cache error: expected %T, got %T", modelStatus, status)
	}

	return modelStatus, nil
}

// LogJujuClient is the logging subsystem name for Juju client operations.
//
// Module names for logging use the format:
// @module=juju.<subsystem>
// e.g.:
//
//	@module=juju.client
const LogJujuClient = "client"

func (sc *sharedClient) Debugf(msg string, additionalFields ...map[string]interface{}) {
	// SubsystemTrace(subCtx, "my-subsystem", "hello, world", map[string]interface{}{"foo": 123})
	// Output:
	// {"@level":"trace","@message":"hello, world","@module":"provider.my-subsystem","foo":123}
	tflog.SubsystemDebug(sc.subCtx, LogJujuClient, msg, additionalFields...)
}

func (sc *sharedClient) Errorf(err error, msg string) {
	tflog.SubsystemError(sc.subCtx, LogJujuClient, msg, map[string]interface{}{"error": err})
}

func (sc *sharedClient) Tracef(msg string, additionalFields ...map[string]interface{}) {
	tflog.SubsystemTrace(sc.subCtx, LogJujuClient, msg, additionalFields...)
}

func (sc *sharedClient) Warnf(msg string, additionalFields ...map[string]interface{}) {
	tflog.SubsystemWarn(sc.subCtx, LogJujuClient, msg, additionalFields...)
}

func getCurrentJujuUser(conn api.Connection) string {
	return conn.AuthTag().Id()
}

// JujuLogger returns a shim that adapts Juju loggo logging to tflog.
func (sc *sharedClient) JujuLogger() *jujuLoggerShim {
	return &jujuLoggerShim{sc: sc}
}

// A shim to translate the juju/loggo package Errorf into
// the tflog SubsystemError. Used by apiclient.NewClient.
type jujuLoggerShim struct {
	sc *sharedClient
}

func (j jujuLoggerShim) Errorf(ctx context.Context, msg string, in ...interface{}) {
	stringInt := make(map[string]interface{}, len(in)+1)
	stringInt["error"] = msg
	for i, v := range in {
		stringInt[strconv.Itoa(i)] = v
	}
	tflog.SubsystemError(j.sc.subCtx, LogJujuClient, "juju api logging", map[string]interface{}{"error": msg})
}

func (j jujuLoggerShim) Criticalf(ctx context.Context, msg string, args ...any) {
	tflog.SubsystemError(j.sc.subCtx, LogJujuClient, fmt.Sprintf(msg, args...))
}

func (j jujuLoggerShim) Warningf(ctx context.Context, msg string, args ...any) {
	tflog.SubsystemWarn(j.sc.subCtx, LogJujuClient, fmt.Sprintf(msg, args...))
}

func (j jujuLoggerShim) Infof(ctx context.Context, msg string, args ...any) {
	tflog.SubsystemInfo(j.sc.subCtx, LogJujuClient, fmt.Sprintf(msg, args...))
}

func (j jujuLoggerShim) Debugf(ctx context.Context, msg string, args ...any) {
	tflog.SubsystemDebug(j.sc.subCtx, LogJujuClient, fmt.Sprintf(msg, args...))
}

func (j jujuLoggerShim) Tracef(ctx context.Context, msg string, args ...any) {
	tflog.SubsystemTrace(j.sc.subCtx, LogJujuClient, fmt.Sprintf(msg, args...))
}

func (j jujuLoggerShim) Logf(ctx context.Context, level logger.Level, labels logger.Labels, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	additionalFields := make(map[string]interface{}, len(labels))
	for k, v := range labels {
		additionalFields[k] = v
	}
	switch level {
	case 0: // Trace
		tflog.SubsystemTrace(j.sc.subCtx, LogJujuClient, msg, additionalFields)
	case 1: // Debug
		tflog.SubsystemDebug(j.sc.subCtx, LogJujuClient, msg, additionalFields)
	case 2: // Info
		tflog.SubsystemInfo(j.sc.subCtx, LogJujuClient, msg, additionalFields)
	case 3: // Warning
		tflog.SubsystemWarn(j.sc.subCtx, LogJujuClient, msg, additionalFields)
	case 4: // Error/Critical
		tflog.SubsystemError(j.sc.subCtx, LogJujuClient, msg, additionalFields)
	}
}

func (j jujuLoggerShim) IsLevelEnabled(level logger.Level) bool {
	return true
}

func (j jujuLoggerShim) GetChildByName(name string) logger.Logger {
	return jujuLoggerShim{sc: j.sc}
}

func (j jujuLoggerShim) Helper() {
	// No-op for terraform logging
}

func (j jujuLoggerShim) Child(name string, tags ...string) logger.Logger {
	return jujuLoggerShim{sc: j.sc}
}
