// Package gateway runs the models: it reconciles Model resources, starts,
// drains and ends their replicas, builds and fetches their images and plans
// their standbys. Requests reach it through the proxy.
//
// The files of the package by topic:
//
//   - controller.go: the reconciler of Models
//   - status.go: the status of a Model
//   - build.go: images built on nodes
//   - registry.go: images fetched from and pruned in the registry
//   - replicas.go: standbys, idle and stranded replicas, minReplicas
//   - activator.go: the per-node queue of starts and builds
//   - placement.go: where a replica starts
//   - activate.go: starting a replica from a standby or an image
//   - evict.go: making room on a node
//   - standby.go: standbys in host RAM
//   - slots.go: GPU slots and room for builds
//   - plan.go: the standby planner
//   - actions.go: actions from the dashboard
//
// Subpackages:
//
//   - router: model names, queues, endpoints and draining
//   - proxy: the OpenAI-compatible HTTP endpoint
//   - demand: what the gateway learns about the demand of a model
//   - metrics: Prometheus metrics
package gateway
