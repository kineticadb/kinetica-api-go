package kinetica

// The types below were part of the first release, written by hand. The
// generated layer replaced them: its requests and responses take option maps
// built by the generated <Endpoint>Options structs, and its enumerated
// fields are strings, with their values in the constants package. They are
// kept, deprecated, so that code written against the first release still
// compiles. Nothing in the client reads them.
//
// The enumerations are aliases of string, so their values can still be given
// to the generated string fields; they have lost their String methods, as an
// alias of string cannot have methods.

// AdminAddHostRequestOptions held the options of /admin/add/host.
//
// Deprecated: use AdminAddHostOptions.
type AdminAddHostRequestOptions struct {
	DryRun               bool
	AcceptsFailover      bool
	PublicAddress        string
	HostManagerPublicURL string
	RamLimit             uint64
	GPUs                 []int
}

// AdminAddRanksRequestOptions held the options of /admin/add/ranks.
//
// Deprecated: use AdminAddRanksOptions.
type AdminAddRanksRequestOptions struct {
	DryRun bool `avro:"dry_run"`
}

// AdminBackupBeginRequestOptions held the options of /admin/backup/begin.
//
// Deprecated: use AdminBackupBeginOptions.
type AdminBackupBeginRequestOptions struct{}

// AdminBackupEndRequestOptions held the options of /admin/backup/end.
//
// Deprecated: use AdminBackupEndOptions.
type AdminBackupEndRequestOptions struct{}

// AdminRemoveHostRequestOptions held the options of /admin/remove/host.
//
// Deprecated: use AdminRemoveHostOptions.
type AdminRemoveHostRequestOptions struct {
	DryRun bool
}

// AdminRemoveRanksRequestOptions held the options of /admin/remove/ranks.
//
// Deprecated: use AdminRemoveRanksOptions.
type AdminRemoveRanksRequestOptions struct {
	RebalanceShardedData   bool
	RebalanceUnshardedData bool
	Aggressiveness         int
}

// AdminShutdownRequestOptions held the options of /admin/shutdown.
//
// Deprecated: use AdminShutdownOptions.
type AdminShutdownRequestOptions struct{}

// AlterGraphRequestOptions held the options of /alter/graph.
//
// Deprecated: use AlterGraphOptions.
type AlterGraphRequestOptions struct {
	// ServerId - Indicates which graph server(s) to send the request to.
	// Default is to send to get information about all the servers.
	ServerID string `avro:"server_id"`
	// BypassClientCheck - Set for non-user requests.
	BypassClientCheck bool `avro:"bypass_client_check"`
}

// AlterUserRequestOptions held the options of /alter/user.
//
// Deprecated: use AlterUserOptions.
type AlterUserRequestOptions struct{}

// CreateSchemaRequestOptions held the options of /create/schema.
//
// Deprecated: use CreateSchemaOptions.
type CreateSchemaRequestOptions struct {
	// NoErrorIfExists - If true, prevents an error from occurring if the schema already exists.
	NoErrorIfExists bool `avro:"no_error_if_exists"`
}

// DropSchemaRequestOptions held the options of /drop/schema.
//
// Deprecated: use DropSchemaOptions.
type DropSchemaRequestOptions struct {
	NoErrorIfNotExists bool `avro:"no_error_if_not_exists"`
	Cascade            bool `avro:"cascade"`
}

// CreateResourceGroupRequestOptions held the options of
// /create/resourcegroup.
//
// Deprecated: use CreateResourceGroupOptions.
type CreateResourceGroupRequestOptions struct {
	// MaxCpuConcurrency - Maximum number of simultaneous threads that will be used to execute a request
	// for this group.
	MaxCpuConcurrency string `avro:"max_cpu_concurrency"`
	// MaxData - Maximum amount of cumulative ram usage regardless of tier status for this group.
	MaxData string `avro:"max_data"`
	// MaxSchedulingPriority - Maximum priority of a scheduled task for this group.
	MaxSchedulingPriority string `avro:"max_scheduling_priority"`
	// MaxTierPriority - Maximum priority of a tiered object for this group.
	MaxTierPriority string `avro:"max_tier_priority"`
}

// DeleteResourceGroupRequestOptions held the options of
// /delete/resourcegroup.
//
// Deprecated: use DeleteResourceGroupOptions.
type DeleteResourceGroupRequestOptions struct {
	Cascade bool `avro:"cascade_delete"`
}

// RequestEncodingEnum is the encoding of a job's request payload, the
// request_encoding of /create/job.
//
// Deprecated: CreateJobRequest.RequestEncoding is a string; its values are in
// the constants package.
type RequestEncodingEnum = string

// The values of RequestEncodingEnum.
//
// Deprecated: use the constants package.
const (
	RequestEncodingBinary RequestEncodingEnum = "binary"
	RequestEncodingJSON   RequestEncodingEnum = "json"
	RequestEncodingSnappy RequestEncodingEnum = "snappy"
)

// JobStatusEnum is the status of a submitted job, the job_status of
// /get/job.
//
// Deprecated: GetJobResponse.JobStatus is a string; its values are in the
// constants package.
type JobStatusEnum = string

// The values of JobStatusEnum.
//
// Deprecated: use the constants package.
const (
	// JobStatusRunning - The job is currently executing.
	JobStatusRunning JobStatusEnum = "RUNNING"
	// JobStatusDone - The job execution has successfully completed.
	JobStatusDone JobStatusEnum = "DONE"
	// JobStatusError - The job was attempted, but an error was encountered.
	JobStatusError JobStatusEnum = "ERROR"
	// JobStatusCancelled - Job cancellation was requested while the execution was in progress.
	JobStatusCancelled JobStatusEnum = "CANCELLED"
)

// AlterGraphActionEnum is an action of /alter/graph.
//
// Deprecated: AlterGraphRequest.Action is a string; its values are in the
// constants package.
type AlterGraphActionEnum = string

// The values of AlterGraphActionEnum.
//
// Deprecated: use the constants package.
const (
	AlterGraphActionAddTableMonitor AlterGraphActionEnum = "add_table_monitor"
	AlterGraphActionResetClient     AlterGraphActionEnum = "reset_client"
	AlterGraphActionResetServer     AlterGraphActionEnum = "reset_server"
	AlterGraphActionCancelTask      AlterGraphActionEnum = "cancel_task"
	AlterGraphActionAlterLogger     AlterGraphActionEnum = "alter_logger"
	AlterGraphActionDeleteAll       AlterGraphActionEnum = "delete_all"
	AlterGraphActionStatus          AlterGraphActionEnum = "status"
	AlterGraphActionCollectGraphs   AlterGraphActionEnum = "collect_graphs"
	AlterGraphActionRestoreGraphs   AlterGraphActionEnum = "restore_graphs"
)

// AlterUserActionEnum is an action of /alter/user.
//
// Deprecated: AlterUserRequest.Action is a string; its values are in the
// constants package.
type AlterUserActionEnum = string

// The values of AlterUserActionEnum.
//
// Deprecated: use the constants package.
const (
	AlterUserActionSetPassword      AlterUserActionEnum = "set_password"
	AlterUserActionSetResourceGroup AlterUserActionEnum = "set_resource_group"
	AlterUserActionSetDefaultSchema AlterUserActionEnum = "set_default_schema"
)

// CreateResourceGroupRankingEnum is the ranking of /create/resourcegroup.
//
// Deprecated: CreateResourceGroupRequest.Ranking is a string; its values are
// in the constants package.
type CreateResourceGroupRankingEnum = string

// The values of CreateResourceGroupRankingEnum.
//
// Deprecated: use the constants package.
const (
	CreateResourceGroupRankingFirst  CreateResourceGroupRankingEnum = "first"
	CreateResourceGroupRankingLast   CreateResourceGroupRankingEnum = "last"
	CreateResourceGroupRankingBefore CreateResourceGroupRankingEnum = "before"
	CreateResourceGroupRankingAfter  CreateResourceGroupRankingEnum = "after"
)
