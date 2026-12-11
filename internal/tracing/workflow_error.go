package tracing

import (
	"context"
	"errors"
)

// WorkflowErrorCode identifies a failure without exporting error text or caller
// input. Values are converted to a fixed vocabulary before entering telemetry.
type WorkflowErrorCode int

const (
	WorkflowErrorUnknown WorkflowErrorCode = iota
	WorkflowErrorCanceled
	WorkflowErrorDeadlineExceeded
	WorkflowErrorInterrupted
	WorkflowErrorPromptNonInteractive
	WorkflowErrorSSHMachineList
	WorkflowErrorSSHMachineLookup
	WorkflowErrorSSHMachineNotFound
	WorkflowErrorSSHMachineNotStarted
	WorkflowErrorSSHMachineAppMismatch
	WorkflowErrorSSHNoStartedMachines
	WorkflowErrorSSHNoMachinesInRegion
	WorkflowErrorSSHMachineRegionMismatch
	WorkflowErrorSSHNoMachinesInProcessGroup
	WorkflowErrorSSHMachineProcessGroupMismatch
	WorkflowErrorSSHSelectionFlags
	WorkflowErrorSSHMachinePrompt
	WorkflowErrorSSHContainerFlags
	WorkflowErrorSSHContainerNotFound
	WorkflowErrorSSHContainerPrompt
	WorkflowErrorSSHDNS
	WorkflowErrorSSHMachineStart
	WorkflowErrorSSHMachineStartWait
	WorkflowErrorMPGConnection
	WorkflowErrorMPGSQLScript
	WorkflowErrorDeployerAppNameMissing
	WorkflowErrorDeployerOrgSlugMissing
	WorkflowErrorDeployerRepositoryUrlInvalid
	WorkflowErrorDeployerConfigMissing
	WorkflowErrorDeployerSourceDirectoryUnavailable
	WorkflowErrorDeployerSourceSetupFailed
	WorkflowErrorDeployerGitFetchFailed
	WorkflowErrorDeployerGitCheckoutFailed
	WorkflowErrorDeployerPlanFailed
	WorkflowErrorDeployerPlanManifestInvalid
	WorkflowErrorDeployerCustomizationFailed
	WorkflowErrorDeployerRuntimeUnsupported
	WorkflowErrorDeployerRuntimeVersionInvalid
	WorkflowErrorDeployerRuntimeInstallFailed
	WorkflowErrorDeployerGenerationFailed
	WorkflowErrorDeployerConfigReadFailed
	WorkflowErrorDeployerConfigOutputInvalid
	WorkflowErrorDeployerBranchPreparationFailed
	WorkflowErrorDeployerBuildFailed
	WorkflowErrorDeployerPostgresProvisioningFailed
	WorkflowErrorDeployerPostgresAttachFailed
	WorkflowErrorDeployerRolloutFailed
	WorkflowErrorDeployerCustomCommandFailed
	WorkflowErrorDeployerChildStartFailed
	WorkflowErrorDeployerOrchestrationFailed
	WorkflowErrorSSHAppLookup
	WorkflowErrorOrganizationLookup
	WorkflowErrorWireGuardPeerValidation
	WorkflowErrorWireGuardAgent
	WorkflowErrorWireGuardTunnelSetup
	WorkflowErrorWireGuardTunnelProbe
	WorkflowErrorWireGuardTunnelUnavailable
	WorkflowErrorSSHCertificateIssue
	WorkflowErrorSSHCredentials
	WorkflowErrorSSHDial
	WorkflowErrorSSHHandshake
	WorkflowErrorSSHSessionOpen
	WorkflowErrorSSHSessionTarget
	WorkflowErrorSSHLocalTerminal
	WorkflowErrorSSHPTYRequest
	WorkflowErrorSSHSessionIO
	WorkflowErrorSSHShellStart
	WorkflowErrorSSHExecStart
	WorkflowErrorSSHAppNotFound
	WorkflowErrorProxyTargetDNS
	WorkflowErrorProxyListenerSetup
	WorkflowErrorSSHAddressInvalid
	WorkflowErrorSpritesAuthentication
	WorkflowErrorSpritesTokenSetup
	WorkflowErrorMachineSelectionInvalid
	WorkflowErrorMachineLookup
	WorkflowErrorMachineList
	WorkflowErrorMachineNotFound
	WorkflowErrorMachineNoMachines
	WorkflowErrorMachineSelectionPrompt
	WorkflowErrorMachineHostUnreachable
	WorkflowErrorMachineLease
	WorkflowErrorMachineConfiguration
	WorkflowErrorMachineVolumeMissing
	WorkflowErrorConfigurationRead
	WorkflowErrorConfigurationWrite
	WorkflowErrorAppLookup
	WorkflowErrorAppCreate
	WorkflowErrorAppWait
	WorkflowErrorRegionSelection
	WorkflowErrorVolumeConfiguration
	WorkflowErrorMPGPsqlUnavailable
	WorkflowErrorMPGPsqlStart
	WorkflowErrorMPGPsqlExit
	WorkflowErrorMPGSQLInput
	WorkflowErrorMPGSQLExecution
	WorkflowErrorMPGPlanLookup
	WorkflowErrorMPGPlanInvalid
	WorkflowErrorScaleConfiguration
	WorkflowErrorScaleApply
	WorkflowErrorSecretsInput
	WorkflowErrorPrompt
	WorkflowErrorMachineConfigurationInvalid
	WorkflowErrorMPGClusterLookup
	WorkflowErrorScaleReleaseMissing
	WorkflowErrorScaleInputInvalid
	WorkflowErrorAppNameInvalid
	WorkflowErrorMPGVersionInvalid
	WorkflowErrorMPGPsqlIO
	WorkflowErrorIPAllocation
	WorkflowErrorCertificateRequest
)

func (code WorkflowErrorCode) String() string {
	names := [...]string{
		"unknown", "canceled", "deadline_exceeded", "interrupted", "prompt_noninteractive",
		"ssh_machine_list_failed", "ssh_machine_lookup_failed", "ssh_machine_not_found",
		"ssh_machine_not_started", "ssh_machine_app_mismatch", "ssh_no_started_machines",
		"ssh_no_machines_in_region", "ssh_machine_region_mismatch",
		"ssh_no_machines_in_process_group", "ssh_machine_process_group_mismatch",
		"ssh_selection_flags_conflict", "ssh_machine_prompt_failed",
		"ssh_container_flags_conflict", "ssh_container_not_found", "ssh_container_prompt_failed",
		"ssh_dns_lookup_failed", "ssh_machine_start_failed", "ssh_machine_start_wait_failed",
		"mpg_connection_failed", "mpg_sql_script_failed",
		"deployer_app_name_missing",
		"deployer_org_slug_missing",
		"deployer_repository_url_invalid",
		"deployer_config_missing",
		"deployer_source_directory_unavailable",
		"deployer_source_setup_failed",
		"deployer_git_fetch_failed",
		"deployer_git_checkout_failed",
		"deployer_plan_failed",
		"deployer_plan_manifest_invalid",
		"deployer_customization_failed",
		"deployer_runtime_unsupported",
		"deployer_runtime_version_invalid",
		"deployer_runtime_install_failed",
		"deployer_generation_failed",
		"deployer_config_read_failed",
		"deployer_config_output_invalid",
		"deployer_branch_preparation_failed",
		"deployer_build_failed",
		"deployer_postgres_provisioning_failed",
		"deployer_postgres_attach_failed",
		"deployer_rollout_failed",
		"deployer_custom_command_failed",
		"deployer_child_start_failed",
		"deployer_orchestration_failed",
		"ssh_app_lookup_failed",
		"organization_lookup_failed",
		"wireguard_peer_validation_failed",
		"wireguard_agent_failed",
		"wireguard_tunnel_setup_failed",
		"wireguard_tunnel_probe_failed",
		"wireguard_tunnel_unavailable",
		"ssh_certificate_issue_failed",
		"ssh_credentials_invalid",
		"ssh_dial_failed",
		"ssh_handshake_failed",
		"ssh_session_open_failed",
		"ssh_session_target_failed",
		"ssh_local_terminal_failed",
		"ssh_pty_request_failed",
		"ssh_session_io_failed",
		"ssh_shell_start_failed",
		"ssh_exec_start_failed",
		"ssh_app_not_found",
		"proxy_target_dns_lookup_failed",
		"proxy_listener_setup_failed",
		"ssh_address_invalid",
		"sprites_authentication_failed",
		"sprites_token_setup_failed",
		"machine_selection_invalid",
		"machine_lookup_failed",
		"machine_list_failed",
		"machine_not_found",
		"machine_no_machines",
		"machine_selection_prompt_failed",
		"machine_host_unreachable",
		"machine_lease_failed",
		"machine_configuration_failed",
		"machine_volume_missing",
		"configuration_read_failed",
		"configuration_write_failed",
		"app_lookup_failed",
		"app_create_failed",
		"app_wait_failed",
		"region_selection_failed",
		"volume_configuration_invalid",
		"mpg_psql_unavailable",
		"mpg_psql_start_failed",
		"mpg_psql_exit_failed",
		"mpg_sql_input_failed",
		"mpg_sql_execution_failed",
		"mpg_plan_lookup_failed",
		"mpg_plan_invalid",
		"scale_configuration_failed",
		"scale_apply_failed",
		"secrets_input_invalid",
		"prompt_failed",
		"machine_configuration_invalid",
		"mpg_cluster_lookup_failed",
		"scale_release_missing",
		"scale_input_invalid",
		"app_name_invalid",
		"mpg_version_invalid",
		"mpg_psql_io_failed",
		"ip_allocation_failed",
		"certificate_request_failed",
	}
	if code < 0 || int(code) >= len(names) {
		return names[WorkflowErrorUnknown]
	}

	return names[code]
}

// DeployerWorkflowErrorCode accepts only the fixed deployer vocabulary.
// A child process cannot place arbitrary text in a workflow span.
func DeployerWorkflowErrorCode(value string) WorkflowErrorCode {
	for code := WorkflowErrorDeployerAppNameMissing; code <= WorkflowErrorDeployerOrchestrationFailed; code++ {
		if value == code.String() {
			return code
		}
	}

	return WorkflowErrorUnknown
}

type workflowError struct {
	err  error
	code WorkflowErrorCode
}

func (err *workflowError) Error() string { return err.err.Error() }

func (err *workflowError) Unwrap() error { return err.err }

// WithWorkflowErrorCode preserves the error's text and chain for the caller,
// while allowing workflow spans to record a code instead of the error text.
func WithWorkflowErrorCode(err error, code WorkflowErrorCode) error {
	if err == nil {
		return nil
	}
	return &workflowError{err: err, code: code}
}

// WithWorkflowErrorFallback describes the failed operation when the returned
// error does not already identify a more specific cause or cancellation.
func WithWorkflowErrorFallback(err error, code WorkflowErrorCode) error {
	if err == nil || WorkflowErrorCodeFor(err) != WorkflowErrorUnknown {
		return err
	}
	return WithWorkflowErrorCode(err, code)
}

// WorkflowErrorCodeFor recovers a source-assigned code through error wrappers.
// Mixed joined failures remain unknown rather than borrowing one cause's code.
// Context cancellation is recorded without assuming the user caused it.
func WorkflowErrorCodeFor(err error) WorkflowErrorCode {
	switch err := err.(type) {
	case *workflowError:
		return err.code
	case interface{ WorkflowErrorCode() WorkflowErrorCode }:
		return err.WorkflowErrorCode()
	case interface{ Unwrap() []error }:
		children := err.Unwrap()
		if len(children) == 0 {
			return WorkflowErrorUnknown
		}
		code := WorkflowErrorCodeFor(children[0])
		for _, child := range children[1:] {
			if WorkflowErrorCodeFor(child) != code {
				return WorkflowErrorUnknown
			}
		}

		return code
	case interface{ Unwrap() error }:
		return WorkflowErrorCodeFor(err.Unwrap())
	default:
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return WorkflowErrorDeadlineExceeded
		case errors.Is(err, context.Canceled):
			return WorkflowErrorCanceled
		default:
			return WorkflowErrorUnknown
		}
	}
}
