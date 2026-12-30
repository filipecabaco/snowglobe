# Clojure + data.json: Clojure's own REPL on OpenJDK 21, with data.json loaded as json.
FROM alpine:3.24.4

RUN apk add --no-cache openjdk21-jre-headless

# Clojure, the two libraries it loads at start (the versions its pom names) and data.json
ADD --checksum=sha256:7fbd2337e34ac57cb501d1b2238ca2544535e2cd62de271d3800f8d2afcfffb7 \
    https://repo1.maven.org/maven2/org/clojure/clojure/1.12.8/clojure-1.12.8.jar /opt/lib/
ADD --checksum=sha256:94cd99b6ea639641f37af4860a643b6ed399ee5a8be5d717cff0b663c8d75077 \
    https://repo1.maven.org/maven2/org/clojure/spec.alpha/0.5.238/spec.alpha-0.5.238.jar /opt/lib/
ADD --checksum=sha256:eb73ac08cf49ba840c88ba67beef11336ca554333d9408808d78946e0feb9ddb \
    https://repo1.maven.org/maven2/org/clojure/core.specs.alpha/0.4.74/core.specs.alpha-0.4.74.jar /opt/lib/
ADD --checksum=sha256:0938c730961d32b331ea7e5cd7c6a822c0a889def79d1c3f2af4dd201fdddeb3 \
    https://repo1.maven.org/maven2/org/clojure/data.json/2.5.2/data.json-2.5.2.jar /opt/lib/

ENV LANG=C.UTF-8 PATH=/usr/lib/jvm/default-jvm/bin:$PATH
WORKDIR /root
# Loading data.json compiles its source, which takes seconds in emulation: do it before the snapshot
CMD ["java", "-Xshare:auto", "-XX:TieredStopAtLevel=1", "-cp", "/opt/lib/*", "clojure.main", \
     "-e", "(require '[clojure.data.json :as json])", "-r"]

LABEL snowglobe.title="Clojure + data.json in the browser" \
      snowglobe.ready="user=> " \
      snowglobe.memory="768" \
      snowglobe.exercise='["(json/write-str {:name \"Ada\" :born 1815})", "(json/read-str \"{\\\"x\\\": 3, \\\"y\\\": 4}\" :key-fn keyword)", "(->> (range 1 11) (filter odd?) (map #(* % %)) (reduce +))", "(take 10 (map first (iterate (fn [[a b]] [b (+ a b)]) [0 1])))", "(sort-by val > (frequencies \"snowglobe\"))", "(reduce + (pmap #(reduce + (range %)) (range 200)))", "(/ 1 0)"]'
