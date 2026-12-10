package config

type AppUntypedConfig struct {
	Server   ServerConf   `json:"server" yaml:"server"`
	Timeout  int          `json:"timeout" yaml:"timeout"`
	Retries  int          `json:"retries" yaml:"retries"`
	Verbose  bool         `json:"verbose" yaml:"verbose"`
	NoColor  bool         `json:"no-color" yaml:"no-color"`
	Output   string       `json:"output" yaml:"output"`
	Quiet    bool         `json:"quiet" yaml:"quiet"`
	ExitCode int          `json:"exit-code" yaml:"exit-code"`
	Transfer TransferConf `json:"transfer" yaml:"transfer"`
}

// TransferConf holds the sizes, in MiB, from which a large file is transferred in pieces.
type TransferConf struct {
	// UploadSessionThresholdMB is the size from which publish sends a file by upload session.
	UploadSessionThresholdMB int `json:"upload-session-threshold-mb" yaml:"upload-session-threshold-mb"`
	// DownloadRangesThresholdMB is the size from which download fetches a file by ranges.
	DownloadRangesThresholdMB int `json:"download-ranges-threshold-mb" yaml:"download-ranges-threshold-mb"`
}

type ServerConf struct {
	BaseUrl     string `json:"url" yaml:"url"`
	UploadToken string `json:"upload_token" yaml:"upload_token"`
	CaFile      string `json:"ca_file" yaml:"ca_file"`
}
