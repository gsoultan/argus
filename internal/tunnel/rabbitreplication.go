package tunnel

// RabbitOpReplication reads where each queue's copies live: the cluster's
// nodes, and for every queue in the vhost its type, the node it leads on,
// its members and which of them are online. It is browsing, like the
// overview, so any level may ask and nothing is recorded.
const RabbitOpReplication = "replication"
