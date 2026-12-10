#!/bin/bash
# Runs inside the mongo image: a throwaway two-member replica set with the data
# that integration_test.go needs. Start it with `make test-mongo`.
set -e
openssl rand -base64 48 > /tmp/kf; chmod 400 /tmp/kf; mkdir -p /d1 /d2
for i in 1 2; do
  mongod --replSet rs --port 3711$i --dbpath /d$i --bind_ip_all --keyFile /tmp/kf \
    --wiredTigerCacheSizeGB 0.3 --fork --logpath /d$i/log >/dev/null
done
m="mongosh --quiet --port 37111"
$m --eval 'rs.initiate({_id:"rs",members:[{_id:0,host:"localhost:37111",priority:2},{_id:1,host:"localhost:37112",priority:0}]})' >/dev/null
until $m --eval 'db.hello().isWritablePrimary' | grep -q true; do sleep 1; done
$m admin --eval 'db.createUser({user:"root",pwd:"root",roles:["root"]})' >/dev/null
$m -u root -p root admin --eval '
db.createUser({user:"ro",pwd:"ro",roles:[{role:"read",db:"t"}]});
const t=db.getSiblingDB("t"), pad="x".repeat(400), all={writeConcern:{w:2}};
for(let k=0;k<40;k++){const a=[];for(let i=0;i<5000;i++){const n=k*5000+i;a.push({_id:n,u:n,s:n%7,v:n%1000,pad})}t.big.insertMany(a,all)}
t.big.createIndex({u:1}); t.big.createIndex({v:1},{sparse:true});
const b=[];for(let i=0;i<500;i++)b.push({_id:i,u:i,name:"n"+i});t.small.insertMany(b,all);' >/dev/null
echo ready
tail -f /dev/null
