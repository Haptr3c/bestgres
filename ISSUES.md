# Issues

1. [ ] Configmaps don't always get deleted for some reason? need to verify that they have the right ownership. Might be a race condition issue with testing script. Cause: Patroni creates them again while its pod is stopping, after the owner is gone. A new cluster with the same name cleans them up.
2. [x] Coordinator gets stuck with no leader configmap sometimes, need to investigate why this happens.
3. [x] Replicas for shardedclusters aren't working, need to make specific bootstrap codepaths for that situation, right now they're just trying to do the default for sharded coord/worker bootstrapping.
