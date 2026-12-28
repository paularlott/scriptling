#!/usr/bin/env scriptling
"""Example demonstrating leader election with gossip.

Creates three nodes that elect a leader by majority vote, stops the leader,
and waits for the other two to elect a new one. Every node runs its own
election, as each one votes. Demonstrates event handlers and leader state
queries.
"""

import scriptling.net.gossip as gossip
import scriptling.runtime as runtime
import time

print("=== Gossip Leader Election Demo ===\n")

events = runtime.sync.Queue("leader_events", maxsize=50)


def wait_for(check, seconds=20):
    """Wait until check() is true. Returns False if that takes too long."""
    deadline = time.time() + seconds
    while time.time() < deadline:
        if check():
            return True
        time.sleep(0.05)
    return False


def show_events():
    while events.size() > 0:
        evt = events.get()
        print(f"  Event on {evt['on']}: {evt['event']} -> {names[evt['node_id']]}")


def record(name):
    return lambda event, node_id: events.put({"on": name, "event": event, "node_id": node_id})


# Create three nodes and join them into a cluster
nodes = []
names = {}
for name, port in [("node-A", 19201), ("node-B", 19202), ("node-C", 19203)]:
    cluster = gossip.create(bind_addr=f"127.0.0.1:{port}")
    cluster.start()
    cluster.set_metadata("name", name)
    if nodes:
        cluster.join(["127.0.0.1:19201"])
    nodes.append({"name": name, "cluster": cluster})
    names[cluster.node_id()] = name
    print(f"{name}: {cluster.node_id()}")

wait_for(lambda: all([n["cluster"].num_alive() == 3 for n in nodes]))
print(f"\nCluster formed: {nodes[0]['cluster'].num_alive()} alive nodes")

# Start an election on every node, with the same settings. min_cluster_size is
# above half of the three nodes, so there can never be two leaders.
print("\nStarting leader election...")
for n in nodes:
    election = n["cluster"].create_leader_election(
        check_interval="500ms",
        leader_timeout="2s",
        min_cluster_size=2,
    )
    for event in ["elected", "became_leader", "stepped_down", "lost"]:
        election.on_event(event, record(n["name"]))
    n["election"] = election
    election.start()

# There is no leader straight away: the nodes have to vote first
wait_for(lambda: all([n["election"].has_leader() for n in nodes]))
for n in nodes:
    leader_id = n["election"].get_leader_id()
    print(f"{n['name']}: leader is {names.get(leader_id)}, is_leader={n['election'].is_leader()}")
time.sleep(0.2)
show_events()

leader = [n for n in nodes if n["election"].is_leader()][0]
others = [n for n in nodes if n["name"] != leader["name"]]

# Demonstrate leader-scoped messaging
print(f"\n{leader['name']} is the leader, can send to eligible peers")
leader["election"].send_to_peers(gossip.MSG_USER, {"from": "leader"})

# Stop the leader: the other two are a majority and elect one of them
print("\n--- Leader Failover Test ---")
print(f"Stopping {leader['name']} (current leader)...")
leader["election"].stop()
leader["cluster"].stop()

wait_for(lambda: any([n["election"].is_leader() for n in others]))
wait_for(lambda: all([n["election"].has_leader() for n in others]))
for n in others:
    leader_id = n["election"].get_leader_id()
    print(f"{n['name']}: leader is {names.get(leader_id)}, is_leader={n['election'].is_leader()}")
time.sleep(0.2)
show_events()

# Clean up remaining
for n in others:
    n["election"].stop()
    n["cluster"].stop()
print("\nAll nodes stopped.")
print("\n=== Demo Complete ===")
