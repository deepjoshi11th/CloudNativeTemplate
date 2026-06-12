1. To install redis
```shell
helm repo add bitnami https://charts.bitnami.com/bitnami
helm repo update 
```
2. Create the redis-values.yaml and run
```shell
 helm install redis-ha bitnami/redis --namespace redis --create-namespace  -f kubernetes/redis-values.yaml
```
This is the connection details
```yaml
NAME: redis-ha
LAST DEPLOYED: Mon Jun  8 16:59:32 2026
NAMESPACE: redis
STATUS: deployed
REVISION: 1
DESCRIPTION: Install complete
TEST SUITE: None
NOTES:
CHART NAME: redis
CHART VERSION: 27.0.4
APP VERSION: 8.8.0

```

3. Then export the redis password to env variable
```shell
export REDIS_PASSWORD=$(kubectl get secret --namespace redis redis-ha -o jsonpath="{.data.redis-password}" | base64 -d)
```
4. Create a redis-cli client
```shell
kubectl run --namespace redis redis-client --restart='Never'  --env REDIS_PASSWORD=$REDIS_PASSWORD  --image registry-1.docker.io/bitnami/redis:latest --command -- sleep infinity
```
5. Open the client shell
```shell
 kubectl run --namespace redis redis-client --restart='Never'  --env REDIS_PASSWORD=$REDIS_PASSWORD  --image registry-1.docker.io/bitnami/redis:latest --command -- sleep infinity
```
6. Connect to redis server in sentinel mode
```shell
 REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli -h redis-ha -p 26379
```
7. Connect to redis server in read only mode
```shell
 REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli -h redis-ha -p 6379
```
8. Port forward to connect from outside.
```shell
kubectl port-forward --namespace redis svc/redis-ha 6379:6379 &
REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli -h 127.0.0.1 -p 6379
```
