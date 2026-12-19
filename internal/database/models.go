package database

import (
	"time"

	"gorm.io/datatypes"
)

type Daemon struct {
	ID          string `gorm:"type:char(36);primaryKey"`
	AccountID   string `gorm:"size:191;index;not null"`
	WorkspaceID string `gorm:"size:191;index;not null"`
	Name        string `gorm:"size:191;not null"`
	SecretHash  string `gorm:"size:255;not null" json:"-"`
	// HostID is the stable machine identity the daemon reports with its
	// metrics; credential scopes can link to it instead of daemon ids.
	HostID  string `gorm:"size:191;index"`
	Enabled bool   `gorm:"not null;index"`
	// TerminalRelayEnabled opts the host into cloud-relayed interactive
	// terminals. Off by default: enabling it lets workspace members open a
	// shell on the host through the cloud relay.
	TerminalRelayEnabled bool `gorm:"column:terminal_relay_enabled"`
	LastSeenAt           *time.Time
	DisconnectedAt       *time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type DaemonMetric struct {
	ID                 string `gorm:"type:char(36);primaryKey"`
	DaemonID           string `gorm:"size:191;index;not null"`
	SentAt             time.Time
	ReceivedAt         time.Time `gorm:"index;not null"`
	UptimeSeconds      int64
	ProcessMemoryBytes int64
	CPUPercent         float64
	CPUCount           int
	Load1              float64
	Load5              float64
	Load15             float64
	MemoryUsedPercent  float64
	MemoryUsedBytes    uint64
	MemoryTotalBytes   uint64
	SwapTotalKb        int64
	SwapFreeKb         int64
	DiskTotalKb        int64
	DiskAvailableKb    int64
	NetRxBytes         uint64
	NetTxBytes         uint64
	WebhookExecutions  uint64
	WebhookFailures    uint64
	// HealthScore/HealthStatus are the daemon's own evaluation of the sample
	// (0..100 and healthy|degraded|critical). They are stored with the metric
	// so health history and the latest score need no separate ingest route.
	HealthScore  int
	HealthStatus string `gorm:"size:16"`
}

type DaemonAction struct {
	DaemonID        string `gorm:"size:191;primaryKey;not null"`
	Name            string `gorm:"size:128;primaryKey;not null"`
	DisplayName     string `gorm:"size:128"`
	Enabled         bool   `gorm:"not null"`
	NotifyOnSuccess bool   `gorm:"not null"`
	NotifyOnFailure bool   `gorm:"not null"`
	Timeout         string `gorm:"size:32"`
	Cwd             string `gorm:"size:1024"`
	User            string `gorm:"size:64"`
	UpdatedAt       time.Time
}

// DaemonLog is one bounded container log line uploaded by a daemon. Logs are
// scoped to the daemon/workspace for retention and user-facing queries.
type DaemonLog struct {
	ID          string    `gorm:"type:char(36);primaryKey"`
	DaemonID    string    `gorm:"size:191;index;not null"`
	ContainerID string    `gorm:"size:128;index;not null"`
	Timestamp   time.Time `gorm:"index;not null"`
	ReceivedAt  time.Time `gorm:"index;not null"`
	Line        string    `gorm:"type:text;not null"`
}

// DaemonContainer is the cloud-side, centrally inspectable status of one
// managed container reported by a daemon. Rows are upserted by
// (DaemonID, ContainerID) and carry the runtime they came from, because each
// status batch is a snapshot of the runtimes it covers: a container missing
// from it is gone from the host, and its row is dropped by the ingest. That
// matters because a recreate mints a new container id for the same name — the
// old row would otherwise keep answering queries in the state it had when the
// update stopped it. Retention pruning (LastSeenAt) stays as the backstop for
// a daemon that stops reporting altogether.
type DaemonContainer struct {
	DaemonID       string    `gorm:"size:191;primaryKey;not null"`
	ContainerID    string    `gorm:"size:128;primaryKey;not null"`
	Runtime        string    `gorm:"size:64"`
	WorkspaceID    string    `gorm:"size:191;index;not null"`
	Name           string    `gorm:"size:255;not null"`
	Image          string    `gorm:"size:512"`
	State          string    `gorm:"size:64"`
	Status         string    `gorm:"size:255"`
	ComposeProject string    `gorm:"size:255;index"`
	FirstSeenAt    time.Time `gorm:"index"`
	LastSeenAt     time.Time `gorm:"index;not null"`
	ReceivedAt     time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type Notification struct {
	ID          string         `gorm:"type:char(36);primaryKey"`
	AccountID   string         `gorm:"size:191;index;not null"`
	WorkspaceID string         `gorm:"size:191;index;not null"`
	DaemonID    string         `gorm:"size:191;index;not null"`
	Kind        string         `gorm:"size:128;not null"`
	Title       string         `gorm:"size:128;not null"`
	Subtitle    string         `gorm:"size:128"`
	Body        string         `gorm:"size:4096;not null"`
	Metadata    datatypes.JSON `gorm:"type:json"`
	ReadAt      *time.Time
	CreatedAt   time.Time
}

// NotificationPreference stores an account's delivery policy for one topic.
// An empty DaemonID is the account-wide default; a daemon ID overrides it.
type NotificationPreference struct {
	ID          string `gorm:"type:char(36);primaryKey"`
	AccountID   string `gorm:"size:191;not null;uniqueIndex:idx_notification_preferences_scope"`
	WorkspaceID string `gorm:"size:191;not null;index"`
	DaemonID    string `gorm:"size:191;not null;uniqueIndex:idx_notification_preferences_scope"`
	Topic       string `gorm:"size:128;not null;uniqueIndex:idx_notification_preferences_scope"`
	Preference  int    `gorm:"not null"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// WebhookRequest is a webhook invocation queued through the MaidKit cloud
// relay. The daemon polls for pending requests, verifies the HMAC signature
// against its own config, executes the webhook and stores the result here.
type WebhookRequest struct {
	ID        string `gorm:"type:char(36);primaryKey"`
	DaemonID  string `gorm:"size:191;index;not null"`
	Name      string `gorm:"size:128;not null"`
	Body      []byte `gorm:"type:bytea;not null"`
	Signature string `gorm:"size:128;not null"`
	// InvokedBy names the caller: a Solarpass handle or a credential label.
	InvokedBy   string `gorm:"size:191"`
	Status      string `gorm:"size:16;not null;index"`
	LeasedAt    *time.Time
	ResultCode  int
	ResultBody  []byte `gorm:"type:bytea"`
	ResultError string `gorm:"size:512"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Credential is a user-level API credential for CI/CD: a labeled token
// scoped to a subset of daemons, hosts and action names. The plain token is
// shown once at creation; only its hash is stored.
type Credential struct {
	ID          string `gorm:"type:char(36);primaryKey"`
	AccountID   string `gorm:"size:191;index;not null"`
	Label       string `gorm:"size:128;not null"`
	TokenHash   string `gorm:"size:255;not null;uniqueIndex" json:"-"`
	DaemonIDs   string `gorm:"size:4096"` // comma-separated, empty = all
	HostIDs     string `gorm:"size:4096"` // comma-separated, empty = all
	ActionNames string `gorm:"size:4096"` // comma-separated, empty = all
	CreatedAt   time.Time
	LastUsedAt  *time.Time
}

// AgentOperation is one durable workstation-agent request relayed through the
// cloud to a daemon. It is the source of truth for both the gRPC stream and
// the legacy HTTPS polling transport.
type AgentOperation struct {
	ID             string         `gorm:"type:char(36);primaryKey"`
	DaemonID       string         `gorm:"size:191;index;not null"`
	AccountID      string         `gorm:"size:191;index;not null"`
	WorkspaceID    string         `gorm:"size:191;index;not null"`
	Kind           string         `gorm:"size:32;not null"`
	Payload        datatypes.JSON `gorm:"type:json;not null"`
	Status         string         `gorm:"size:16;not null;index"`
	LeaseUntil     *time.Time
	Result         datatypes.JSON `gorm:"type:json"`
	Error          string         `gorm:"size:2048"`
	TimeoutSeconds int
	DeadlineAt     time.Time `gorm:"index;not null"`
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// TerminalSession is one cloud-relayed interactive terminal. The row is
// authorization, audit and admin visibility only: PTY bytes never touch the
// database. The plain ticket is shown once at creation; only its SHA-256 hex
// is stored and it is consumed by the browser socket's first handshake.
type TerminalSession struct {
	ID          string `gorm:"type:char(36);primaryKey"`
	DaemonID    string `gorm:"size:191;index;not null"`
	WorkspaceID string `gorm:"size:191;index;not null"`
	AccountID   string `gorm:"size:191;index;not null"`
	InvokedBy   string `gorm:"size:191"` // handle shown in the daemon audit log
	Shell       string `gorm:"size:1024"`
	User        string `gorm:"size:64"`
	Tmux        string `gorm:"size:64"` // tmux session name, empty for a bare shell
	Columns     int
	Rows        int
	TicketHash  string `gorm:"size:64;not null;index" json:"-"`
	Status      string `gorm:"size:16;not null;index"`
	LeasedAt    *time.Time
	StartedAt   *time.Time
	EndedAt     *time.Time
	ExitCode    int
	Error       string `gorm:"size:512"`
	BytesIn     int64
	BytesOut    int64
	CreatedAt   time.Time
	UpdatedAt   time.Time
}
