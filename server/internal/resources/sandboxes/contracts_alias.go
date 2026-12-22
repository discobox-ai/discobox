package sandboxes

import (
	contract "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

type Provider = contract.Provider
type ProviderManager = contract.ProviderManager
type CreateOptions = contract.CreateOptions
type UpdateOptions = contract.UpdateOptions
type RawSecret = contract.RawSecret
type SandboxRef = contract.SandboxRef
type Use = contract.Use
type Sandbox = contract.Sandbox
type Status = contract.Status
type AssignedPort = contract.AssignedPort
type BundlePin = contract.BundlePin
type Delivery = contract.Delivery
type Size = contract.Size
type ResolvedHarnessConfig = contract.ResolvedHarnessConfig
type ProviderStatus = contract.ProviderStatus
type ProviderConfigField = contract.ProviderConfigField
type ProviderDefinition = contract.ProviderDefinition
type StateEvent = contract.StateEvent
type HTTPClientLease = transport.HTTPClientLease
type PoolRuntime = contract.PoolRuntime
type PoolManager = contract.PoolManager
type ImageUnavailableError = contract.ImageUnavailableError
type SnapshotPendingError = contract.SnapshotPendingError
type PowerDownReason = contract.PowerDownReason
type Wake = contract.Wake
type PoolComingBack = contract.PoolComingBack

var ErrNotFound = contract.ErrNotFound
var ErrAlreadyExists = contract.ErrAlreadyExists
var ErrArchived = contract.ErrArchived
var ErrNoContainer = contract.ErrNoContainer
var ErrPowerDownRefused = contract.ErrPowerDownRefused
var ErrPoolAgentUnsupported = contract.ErrPoolAgentUnsupported
var ErrStartNotAuthorized = contract.ErrStartNotAuthorized

const PowerDownIdle = contract.PowerDownIdle
const PowerDownSleep = contract.PowerDownSleep
const PowerDownExit = contract.PowerDownExit
const PowerDownBlocked = contract.PowerDownBlocked

var ErrImageUnavailable = contract.ErrImageUnavailable
var ErrRootLost = contract.ErrRootLost
var ErrSnapshotPending = contract.ErrSnapshotPending
var ErrNotRunning = contract.ErrNotRunning
var ErrAlreadyRunning = contract.ErrAlreadyRunning
var StatusCreated = contract.StatusCreated
var NewHTTPClientLease = transport.NewHTTPClientLease
var NewProviderManager = contract.NewProviderManager
