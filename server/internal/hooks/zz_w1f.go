package hooks

// StorageChanged tells the other servers of the cluster to reload the storage settings,
// after this server's object storage mover forgot an emptied bucket. Set by
// the cluster package (D6).
var StorageChanged = func() {}
