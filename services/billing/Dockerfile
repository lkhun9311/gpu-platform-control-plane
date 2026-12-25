# The jar is built outside the image with ./gradlew bootJar, so the image build needs no network and no Gradle cache.
# Pinned by digest like the Go images, so a rebuild of the same commit runs on the same base.
FROM eclipse-temurin:21-jre@sha256:29a28010cbba870b62ada5c495c258393aef8476c9ba886059de4901024bbd6b
RUN useradd --system --uid 65532 billing
COPY build/libs/billing-0.1.0.jar /app/billing.jar
# The OpenTelemetry agent build.gradle pins; it runs only when JAVA_TOOL_OPTIONS=-javaagent:/app/otel/opentelemetry-javaagent.jar.
COPY build/otel/opentelemetry-javaagent.jar /app/otel/opentelemetry-javaagent.jar
USER 65532
EXPOSE 8080
# The root filesystem is read-only in the CronJob, so the JVM keeps no perf data file and writes temp files to /tmp only.
ENTRYPOINT ["java", "-XX:MaxRAMPercentage=75", "-XX:-UsePerfData", "-Djava.io.tmpdir=/tmp", "-jar", "/app/billing.jar"]
