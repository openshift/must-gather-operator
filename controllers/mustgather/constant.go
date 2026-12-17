package mustgather

// Constants defining the supported transfer protocols and validation types
const (
	// ValidationServiceAccount represents the validation type for Service account
	ValidationServiceAccount = "Service Account"

	// ProtocolSFTP represents the SFTP (SSH File Transfer Protocol)
	ProtocolSFTP = "SFTP"

	// sftpValidationFailedUserMessage is written to MustGather status and events
	// when SFTP connection validation fails. Network-level details must not
	// appear in CR status because they can be used as a reachability oracle
	// against CR-supplied hosts.
	sftpValidationFailedUserMessage = "unable to connect to the SFTP server"

	// ProtocolTCP represents the TCP protocol
	ProtocolTCP = "tcp"

	// ValidationSFTPCredentials represents the validation type for SFTP credentials
	ValidationSFTPCredentials = "SFTP credentials"

	// ValidationSFTPHostAllowlist is the validation type for SFTP host allowlist checks.
	ValidationSFTPHostAllowlist = "SFTP host allowlist"

	// MaxSFTPValidationRetries is the maximum number of retries for transient SFTP validation errors
	MaxSFTPValidationRetries = 3

	// ValidationImageStream represents the validation type for ImageStream
	ValidationImageStream = "ImageStream"

	// DefaultMustGatherImageEnv represents the environment variable for the default must-gather image
	DefaultMustGatherImageEnv = "DEFAULT_MUST_GATHER_IMAGE"

	// podNameEnvVar is the environment variable name for the current pod's name
	podNameEnvVar = "POD_NAME"
)
