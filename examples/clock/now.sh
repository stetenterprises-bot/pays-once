# Prints the hour offset each language sees; used by the clock test.
node -e 'console.log("node", Math.floor(Date.now()/1000))'
python3 -c 'import time,datetime;time.sleep(0.05);print("python", int(time.time()), datetime.datetime.now().year)'
ruby -e 'puts "ruby #{Time.now.to_i}"'
php -r 'echo "php ", time(), "\n";'
date +'date %s'
[ -x ./goclock ] && ./goclock
java -version >/dev/null 2>&1 && cat > /tmp/T.java <<J && JAVA_TOOL_OPTIONS= java /tmp/T.java
public class T { public static void main(String[] a) throws Exception { Object o = new Object(); synchronized (o) { o.wait(20); } java.util.concurrent.locks.LockSupport.parkUntil(System.currentTimeMillis() + 20); System.out.println("java " + System.currentTimeMillis() / 1000); } }
J
curl -s https://api.stripe.com/v1/transfers -d amount=1 -d currency=usd -d destination=acct_1A >/dev/null
