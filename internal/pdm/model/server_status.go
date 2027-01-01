package model

// AdminServerStatus is the admin-only server status response.
type AdminServerStatus struct {
	Version   string              `json:"version"`
	Commit    string              `json:"commit"`
	BuiltAt   string              `json:"built_at"`
	StartedAt string              `json:"started_at"`
	Disk      *AdminServerDisk    `json:"disk"`
	Memory    *AdminServerMemory  `json:"memory"`
	Database  AdminServerDatabase `json:"database"`
	Storage   AdminServerStorage  `json:"storage"`
	Email     AdminServerEmail    `json:"email"`
}

// AdminServerDisk reports filesystem usage of the data directory.
type AdminServerDisk struct {
	UsedBytes  int64 `json:"used_bytes"`
	TotalBytes int64 `json:"total_bytes"`
}

// AdminServerMemory reports container or host memory usage.
type AdminServerMemory struct {
	UsedBytes  int64 `json:"used_bytes"`
	TotalBytes int64 `json:"total_bytes"`
}

// AdminServerDatabase reports database health, type, and on-disk size.
type AdminServerDatabase struct {
	Status    string `json:"status"`
	Type      string `json:"type"`
	SizeBytes int64  `json:"size_bytes"`
}

// AdminServerStorage reports configured object storage state and last check.
type AdminServerStorage struct {
	Status       string            `json:"status"`
	Type         string            `json:"type"`
	Address      *string           `json:"address"`
	Bucket       *string           `json:"bucket"`
	AccessKeySet bool              `json:"access_key_set"`
	UsedBytes    int64             `json:"used_bytes"`
	CheckedAt    *string           `json:"checked_at"`
	Error        *AdminServerError `json:"error"`
}

// AdminServerEmail reports configured server email state and last check.
type AdminServerEmail struct {
	Status      string            `json:"status"`
	Host        string            `json:"host"`
	Port        int               `json:"port"`
	Encryption  string            `json:"encryption"`
	From        string            `json:"from"`
	UsernameSet bool              `json:"username_set"`
	PasswordSet bool              `json:"password_set"`
	LastSentAt  *string           `json:"last_sent_at"`
	CheckedAt   *string           `json:"checked_at"`
	Error       *AdminServerError `json:"error"`
}

// AdminServerError is a deterministic, secret-free error summary.
type AdminServerError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// AdminServerTestResult is the result of a storage or email admin test.
type AdminServerTestResult struct {
	OK         bool              `json:"ok"`
	DurationMS *int64            `json:"duration_ms,omitempty"`
	Error      *AdminServerError `json:"error,omitempty"`
}
