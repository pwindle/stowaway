// Package all registers every storage backend. Import it for its side effects.
package all

import (
	_ "stowaway/internal/storage/localstore"
	_ "stowaway/internal/storage/pluginstore"
	_ "stowaway/internal/storage/rclonestore"
	_ "stowaway/internal/storage/s3store"
	_ "stowaway/internal/storage/sftpstore"
	_ "stowaway/internal/storage/webdavstore"
)
