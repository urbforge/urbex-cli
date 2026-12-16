# Urbex runtime image for `runtime: java` - see
# docs/decisions/0018-image-build-komodo-gitea-registry.md in urbforge/urbex.
# Builds with the Gradle wrapper (gradlew) if present, else Maven
# (mvnw or pom.xml), and runs the resulting executable jar, which must
# listen on $PORT.
FROM docker.io/library/maven:3.9-eclipse-temurin-21 AS build
WORKDIR /src
COPY . .
RUN if [ -f gradlew ]; then chmod +x gradlew && ./gradlew --no-daemon -q build -x test; \
    elif [ -f mvnw ]; then chmod +x mvnw && ./mvnw -q -DskipTests package; \
    else mvn -q -DskipTests package; fi \
 && jar=$(find target build/libs -maxdepth 1 -name '*.jar' ! -name '*-plain.jar' ! -name '*-sources.jar' ! -name '*-javadoc.jar' 2>/dev/null | head -n 1) \
 && test -n "$jar" && cp "$jar" /app.jar

# Pinned by digest: Temurin 21.0.13.1 is the first JRE with the fix for
# Java4Shell (CVE-2026-114938, urbforge/urbex-cli#130), and a build on a
# node with an older 21-jre cached would otherwise keep using that one.
FROM docker.io/library/eclipse-temurin:21.0.13.1_2-jre@sha256:deee19a121792ea973a52def16ed7c845f981a594df0d6a2720023b0d1ea256b
RUN export DEBIAN_FRONTEND=noninteractive && apt-get update && apt-get install -y --no-install-recommends wget \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /app.jar /app/app.jar
# Java4Shell (CVE-2026-114938, urbforge/urbex-cli#130): OpenJDK's Base64
# intrinsic corrupted memory on CPUs with AVX-512 VBMI. The JRE above has
# the fix; the intrinsic stays off as a second line, at no cost worth
# measuring. The JVM reads JAVA_TOOL_OPTIONS; an app that sets its own
# replaces it. The heap's limit is not here: urbex sets it at deploy
# time from the app's memory, in JDK_JAVA_OPTIONS (urbforge/urbex-cli#202).
ENV JAVA_TOOL_OPTIONS="-XX:-UseBASE64Intrinsics"
RUN useradd --no-create-home app
USER app
ENTRYPOINT ["java", "-jar", "/app/app.jar"]
