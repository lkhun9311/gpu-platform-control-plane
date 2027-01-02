# The jar is built outside the image with ./gradlew bootJar, so the image build needs no network and no Gradle cache.
# Pinned by digest like the Go images, so a rebuild of the same commit runs on the same base.
FROM eclipse-temurin:25-jre@sha256:daac5882d913911e9e6a8636545b89fa774963a97a2f18f57825d288246ff15a
RUN useradd --system --uid 65532 control-api
COPY build/libs/control-api-0.1.0.jar /app/control-api.jar
# The OpenTelemetry agent build.gradle pins; it runs only when JAVA_TOOL_OPTIONS=-javaagent:/app/otel/opentelemetry-javaagent.jar.
COPY build/otel/opentelemetry-javaagent.jar /app/otel/opentelemetry-javaagent.jar
USER 65532
EXPOSE 8080 9090
ENTRYPOINT ["java", "-XX:MaxRAMPercentage=75", "-jar", "/app/control-api.jar"]
