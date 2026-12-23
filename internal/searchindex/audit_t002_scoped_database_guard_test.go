package searchindex

import "mcmods-cn-backend/internal/testsupport"

type auditT002DatabaseScope = testsupport.DatabaseScope
type auditT002DatabaseIdentity = testsupport.DatabaseIdentity

var readAuditT002DatabaseIdentity = testsupport.ReadDatabaseIdentity
var createAuditT002OwnedDatabase = testsupport.CreateOwnedDatabase
var dropAuditT002OwnedDatabase = testsupport.DropOwnedDatabase
var closeAuditT002OwnedPool = testsupport.CloseOwnedPool
var cleanupAuditT002OwnedDatabase = testsupport.CleanupOwnedDatabase
var errAuditT002DatabaseOwnership = testsupport.ErrDatabaseOwnership
