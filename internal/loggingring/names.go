package loggingring

// 上游兼容 logger 名（对齐 Python logging.getLogger(__name__) 与 Web 日志面板预设）。
// 通过 logger.With("logger", name) / Named(logger, name) 写入 ring 的 logger 字段。
const (
	NameAccess        = "beecount.access"
	NameErrors        = "beecount.errors"
	NameDataCleanup   = "beecount.data_cleanup"
	NameMain          = "src.main"
	NameAuth          = "src.routers.auth"
	NameSync          = "src.routers.sync"
	NameWrite         = "src.routers.write"
	NameRead          = "src.routers.read"
	NameProfile       = "src.routers.profile"
	NameAttachments   = "src.routers.attachments"
	NameShared        = "src.routers.shared_resources"
	NameAdmin         = "src.routers.admin"
	NameAdminBackup   = "src.routers.admin_backup"
	NameWS            = "src.routers.ws"
	NameWSManager     = "src.websocket_manager"
	NameDocsRefresh   = "src.services.ai.docs_refresh"
	NameBackupRunner  = "src.services.backup.runner"
	NameBackupRestore = "src.services.backup.restore_runner"
	NameExchangeRate  = "src.services.exchange_rate"
)
