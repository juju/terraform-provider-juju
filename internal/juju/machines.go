// Copyright 2023 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package juju

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/juju/errors"
	"github.com/juju/juju/api"
	apiclient "github.com/juju/juju/api/client/client"
	apimachinemanager "github.com/juju/juju/api/client/machinemanager"
	apimodelconfig "github.com/juju/juju/api/client/modelconfig"
	"github.com/juju/juju/cmd/juju/common"
	"github.com/juju/juju/core/base"
	"github.com/juju/juju/core/constraints"
	"github.com/juju/juju/core/instance"
	"github.com/juju/juju/core/model"
	"github.com/juju/juju/core/storage"
	"github.com/juju/juju/environs/config"
	"github.com/juju/juju/environs/manual"
	"github.com/juju/juju/environs/manual/sshprovisioner"
	"github.com/juju/juju/rpc/params"
	"github.com/juju/names/v5"
)

// MachineNotFoundError is returned when a machine cannot be found.
var MachineNotFoundError = errors.ConstError("machine-not-found")

// NewMachineNotFoundError returns an error indicating that a machine with the given ID was not found.
func NewMachineNotFoundError(machineId string) error {
	return errors.WithType(errors.Errorf("machine %s not found", machineId), MachineNotFoundError)
}

type machinesClient struct {
	SharedClient

	createMu sync.Mutex
}

// CreateMachineInput contains the parameters for creating a machine.
type CreateMachineInput struct {
	ModelUUID   string
	Constraints string
	Disks       string
	Base        string
	Placement   string
	InstanceId  string

	// SSHAddress is the host address of a machine for manual provisioning
	// Note that it has the user too, e.g. user@host
	SSHAddress string

	// PublicKey is the file path to read the public key from
	PublicKeyFile string

	// PrivateKey is the file path to read the private key from
	PrivateKeyFile string
}

// CreateMachineResponse contains the created machine identifier.
type CreateMachineResponse struct {
	ID string
}

// ReadMachineInput contains the parameters for reading a machine.
type ReadMachineInput struct {
	ModelUUID string
	ID        string
}

// ReadMachineResponse contains the machine details returned by ReadMachine.
type ReadMachineResponse struct {
	ID          string
	InstanceID  string
	Base        string
	Constraints string
	Hostname    string
	Status      string
	IPAddresses []string
}

// DestroyMachineInput contains the parameters for removing a machine.
type DestroyMachineInput struct {
	ModelUUID string
	ID        string
}

func newMachinesClient(sc SharedClient) *machinesClient {
	return &machinesClient{
		SharedClient: sc,
	}
}

type targetStatusFunc func(*params.FullStatus) (string, error)

func getMachineStatusFunc(machineID string) targetStatusFunc {
	return func(modelStatus *params.FullStatus) (string, error) {
		machineStatus, ok := modelStatus.Machines[machineID]
		if !ok {
			return "", NewRetryReadError(fmt.Sprintf("machine %q not found", machineID))
		}
		return machineStatus.InstanceStatus.Status, nil
	}
}

func getContainerStatusFunc(containerID, parentMachineID string) targetStatusFunc {
	return func(modelStatus *params.FullStatus) (string, error) {
		machineStatus, ok := modelStatus.Machines[parentMachineID]
		if !ok {
			return "", NewRetryReadError(fmt.Sprintf("machine %q not found", parentMachineID))
		}
		containerStatus, ok := machineStatus.Containers[containerID]
		if !ok {
			return "", NewRetryReadError(fmt.Sprintf("container %q not found in machine %q", containerID, parentMachineID))
		}
		return containerStatus.InstanceStatus.Status, nil
	}
}

func getTargetStatusFunc(machineID string) targetStatusFunc {
	if names.IsContainerMachine(machineID) {
		mt := names.NewMachineTag(machineID)

		return getContainerStatusFunc(machineID, mt.Parent().Id())
	}
	return getMachineStatusFunc(machineID)
}

// CreateMachine provisions a new machine in the specified model.
func (c *machinesClient) CreateMachine(ctx context.Context, input *CreateMachineInput) (*CreateMachineResponse, error) {
	conn, err := c.GetConnection(ctx, &input.ModelUUID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	machineID, err := c.createMachine(ctx, conn, input)
	if err != nil {
		return nil, err
	}
	return &CreateMachineResponse{
		ID: machineID,
	}, nil
}

func (c *machinesClient) createMachine(ctx context.Context, conn api.Connection, input *CreateMachineInput) (string, error) {
	machineAPIClient := apimachinemanager.NewClient(conn)
	modelConfigAPIClient := apimodelconfig.NewClient(conn)

	if input.SSHAddress != "" {
		configAttrs, err := modelConfigAPIClient.ModelGet(ctx)
		if err != nil {
			return "", errors.Trace(err)
		}
		cfg, err := config.New(config.NoDefaults, configAttrs)
		if err != nil {
			return "", errors.Trace(err)
		}
		client := lockedProvisioningClient{ProvisioningClientAPI: machineAPIClient, mu: &c.createMu}
		return manualProvision(ctx, client, cfg,
			input.SSHAddress, input.PublicKeyFile, input.PrivateKeyFile)
	}

	var machineParams params.AddMachineParams
	var err error

	placement := input.Placement
	if placement != "" {
		machineParams.Placement, err = instance.ParsePlacement(placement)
		if err == instance.ErrPlacementScopeMissing {
			placement = input.ModelUUID + ":" + placement
			machineParams.Placement, err = instance.ParsePlacement(placement)
			if err != nil {
				return "", err
			}
		}
	}

	if input.Constraints == "" {
		modelConstraints, err := modelConfigAPIClient.GetModelConstraints(ctx)
		if err != nil {
			return "", err
		}
		machineParams.Constraints = modelConstraints
	} else {
		userConstraints, err := constraints.Parse(input.Constraints)
		if err != nil {
			return "", err
		}
		machineParams.Constraints = userConstraints
	}

	if input.Disks != "" {
		userDisks, err := storage.ParseDirective(input.Disks)
		if err != nil {
			return "", err
		}
		fmt.Println(userDisks)
		machineParams.Disks = []storage.Directive{userDisks}
	} else {
		machineParams.Disks = nil
	}

	jobs := []model.MachineJob{model.JobHostUnits}
	machineParams.Jobs = jobs

	opSys := input.Base
	paramsBase, err := baseFromOperatingSystem(opSys)
	if err != nil {
		return "", err
	}
	machineParams.Base = paramsBase

	addMachineArgs := []params.AddMachineParams{machineParams}

	// There is a bug in juju that affects concurrent creation of machines, so we make
	// all AddMachine calls sequential. Manual provisioning shares this lock through
	// lockedProvisioningClient.
	// TODO (alesstimec): remove once this bug in Juju is fixed.
	c.createMu.Lock()
	machines, err := machineAPIClient.AddMachines(ctx, addMachineArgs)
	if err != nil {
		c.createMu.Unlock()
		return "", err
	}
	c.createMu.Unlock()

	if machines[0].Error != nil {
		return "", machines[0].Error
	}

	return machines[0].Machine, nil
}

func baseFromParams(machineBase *params.Base) (baseStr string, err error) {
	if machineBase == nil {
		return "", errors.NotValidf("no base from machine status")
	}
	channel, err := base.ParseChannel(machineBase.Channel)
	if err != nil {
		return "", err
	}
	// This might cause problems later, but today, no one except for juju internals
	// uses the channel risk. Using the risk makes the base appear to have changed
	// with terraform.
	baseStr = fmt.Sprintf("%s@%s", machineBase.Name, channel.Track)

	return baseStr, err
}

func baseFromOperatingSystem(opSys string) (*params.Base, error) {
	if opSys == "" {
		return nil, nil
	}
	// opSys is a base or a series, check base first.
	info, err := base.ParseBaseFromString(opSys)
	if err != nil {
		return nil, errors.NotValidf("Base or Series %q", opSys)
	}
	base := &params.Base{
		Name:    info.OS,
		Channel: info.Channel.String(),
	}
	base.Channel = fromLegacyCentosChannel(base.Channel)
	return base, nil
}

func fromLegacyCentosChannel(series string) string {
	if strings.HasPrefix(series, "centos") {
		return strings.TrimLeft(series, "centos")
	}
	return series
}

// lockedProvisioningClient serialises AddMachines calls made while manually
// provisioning a machine, sharing the lock createMachine uses for regular
// machines. Concurrent AddMachines calls can fail in Juju with
// "cannot add a new machine: transaction aborted". Only AddMachines is locked,
// so the slower SSH steps of manual provisioning still run in parallel.
type lockedProvisioningClient struct {
	manual.ProvisioningClientAPI
	mu *sync.Mutex
}

// AddMachines calls the wrapped client's AddMachines while holding the lock.
func (c lockedProvisioningClient) AddMachines(ctx context.Context, args []params.AddMachineParams) ([]params.AddMachinesResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ProvisioningClientAPI.AddMachines(ctx, args)
}

// manualProvision calls the sshprovisioner.ProvisionMachine on the Juju side
// to provision an existing machine using ssh_address, public_key and
// private_key in the CreateMachineInput.
func manualProvision(ctx context.Context, client manual.ProvisioningClientAPI,
	config *config.Config, sshAddress string, publicKey string,
	privateKey string) (string, error) {
	// Read the public keys
	authKeys, err := common.ReadAuthorizedKeys(publicKey)
	if err != nil {
		return "", errors.Annotatef(err, "cannot read authorized-keys from : %v", publicKey)
	}

	// Extract the user and host in the SSHAddress
	var host, user string
	if at := strings.Index(sshAddress, "@"); at != -1 {
		user, host = sshAddress[:at], sshAddress[at+1:]
	} else {
		return "", errors.Errorf("invalid ssh_address, expected <user@host>, "+
			"given %v", sshAddress)
	}

	// Prep args for the ProvisionMachine call
	provisionArgs := manual.ProvisionMachineArgs{
		Host:           host,
		User:           user,
		Client:         client,
		Stdin:          os.Stdin,
		Stdout:         os.Stdout,
		Stderr:         os.Stderr,
		AuthorizedKeys: authKeys,
		PrivateKey:     privateKey,
		UpdateBehavior: &params.UpdateBehavior{
			EnableOSRefreshUpdate: config.EnableOSRefreshUpdate(),
			EnableOSUpgrade:       config.EnableOSUpgrade(),
		},
	}

	// Call ProvisionMachine
	machineId, err := sshprovisioner.ProvisionMachine(ctx, provisionArgs)
	if err != nil {
		return "", errors.Trace(err)
	}

	return machineId, nil
}

// ReadMachine retrieves a machine by ID from the specified model.
func (c *machinesClient) ReadMachine(ctx context.Context, input *ReadMachineInput) (*ReadMachineResponse, error) {
	conn, err := c.GetConnection(ctx, &input.ModelUUID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	clientAPIClient := apiclient.NewClient(conn, c.JujuLogger())

	status, err := clientAPIClient.Status(ctx, nil)
	if err != nil {
		return nil, err
	}
	machineIDParts := strings.Split(input.ID, "/")
	machineStatus, exists := status.Machines[machineIDParts[0]]
	if !exists {
		return nil, NewMachineNotFoundError(input.ID)
	}
	c.Tracef("ReadMachine:Machine status result", map[string]interface{}{"machineStatus": machineStatus})
	if len(machineIDParts) > 1 {
		// check for containers
		machineStatus, exists = machineStatus.Containers[input.ID]
		if !exists {
			return nil, NewMachineNotFoundError(input.ID)
		}
	}

	machineStatusString, err := getTargetStatusFunc(input.ID)(status)
	if err != nil {
		return nil, err
	}

	base, err := baseFromParams(&machineStatus.Base)
	if err != nil {
		return nil, err
	}

	return &ReadMachineResponse{
		ID:          machineStatus.Id,
		InstanceID:  string(machineStatus.InstanceId),
		Hostname:    machineStatus.Hostname,
		Constraints: machineStatus.Constraints,
		Base:        base,
		Status:      machineStatusString,
		IPAddresses: machineStatus.IPAddresses,
	}, nil
}

// DestroyMachine removes a machine from the specified model.
func (c *machinesClient) DestroyMachine(ctx context.Context, input *DestroyMachineInput) error {
	conn, err := c.GetConnection(ctx, &input.ModelUUID)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	machineAPIClient := apimachinemanager.NewClient(conn)

	_, err = machineAPIClient.DestroyMachinesWithParams(ctx, false, false, false, (*time.Duration)(nil), input.ID)
	if err != nil {
		return err
	}

	return nil
}

// ListMachines returns the list of machine IDs in the given model.
func (c *machinesClient) ListMachines(ctx context.Context, modelUUID string) ([]string, error) {
	conn, err := c.GetConnection(ctx, &modelUUID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	clientAPIClient := apiclient.NewClient(conn, c.JujuLogger())

	status, err := clientAPIClient.Status(ctx, nil)
	if err != nil {
		return nil, err
	}

	machineIDs := make([]string, 0, len(status.Machines))
	for machineID := range status.Machines {
		machineIDs = append(machineIDs, machineID)
		for containerID := range status.Machines[machineID].Containers {
			machineIDs = append(machineIDs, containerID)
		}
	}

	return machineIDs, nil
}
