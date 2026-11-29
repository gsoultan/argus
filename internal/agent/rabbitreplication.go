package agent

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
)

// rabbitReplicationQueues bounds the queues one replication read lists: a
// vhost with more is shown in part, and says so.
const rabbitReplicationQueues = 2000

// replication answers RabbitOpReplication: the nodes of the cluster and
// where each queue of the vhost keeps its copies. A quorum queue or stream
// names its leader, its members and the members online; a classic queue
// lives on one node, which is the point the console makes about it.
//
// The node list needs RabbitMQ's monitoring tag, which a read level does
// not have; without it the answer carries no nodes and the console works
// out the cluster from the queues' members instead.
func (s *rabbitSession) replication(ctx context.Context) (any, error) {
	q := url.Values{"page": {"1"}, "page_size": {"500"},
		"columns": {"name,type,node,leader,members,online,state,messages,consumers"}}
	var queues []any
	total := 0
	for page := 1; len(queues) < rabbitReplicationQueues; page++ {
		q.Set("page", strconv.Itoa(page))
		var p struct {
			Items     []any `json:"items"`
			Total     int   `json:"filtered_count"`
			PageCount int   `json:"page_count"`
		}
		if _, err := s.call(ctx, http.MethodGet, "/api/queues/"+s.v()+"?"+q.Encode(), nil, &p); err != nil {
			return nil, err
		}
		queues = append(queues, p.Items...)
		total = p.Total
		if page >= p.PageCount || len(p.Items) == 0 {
			break
		}
	}
	queues = queues[:min(len(queues), rabbitReplicationQueues)]
	var nodes any
	if _, err := s.call(ctx, http.MethodGet, "/api/nodes?columns=name,running,type,partitions,uptime", nil, &nodes); err != nil {
		var re errRabbit
		if !errors.As(err, &re) {
			return nil, err
		}
		nodes = nil
	}
	return map[string]any{"nodes": nodes, "queues": queues, "total": total}, nil
}
