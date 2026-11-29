# RabbitMQ in the broker workspace

Agent `internal/agent/rabbitmq.go` (management API as the person's per-level
user), ops and levels in `internal/tunnel/datastore.go` (`rabbitOps`), console
`web/src/components/broker/`. Browsing ops (`rabbitBrowse`) are not recorded.

## Replication (2026-11)

`replication` op (`RabbitOpReplication`, LevelRead, browse): `/api/queues/<vhost>`
with `name,type,node,leader,members,online,state,messages,consumers`, paged,
capped at 2000 (`total` says how many there were), plus `/api/nodes`
(`name,running,type,partitions,uptime`). The node list needs the monitoring
tag, which read/write/owner users lack: a refusal leaves `nodes` null rather
than failing the answer, and the console takes the cluster from the queues'
members and nodes.

`web/src/lib/rabbitReplication.ts` judges each queue: quorum/stream with fewer
than a majority online = `lost`; any member offline = `degraded`; fewer
members than `min(3, cluster size)` = `under`; classic on a multi-node cluster
= `single` (`lost` if its node is down). A node marked not running counts its
members offline even if the queue still lists them online. `leadersLopsided`
flags a node leading more than twice its share (suggests `rabbitmq-queues
rebalance quorum`). Tab `Replication` in `BrokerWorkspace`, polled every 15 s.
