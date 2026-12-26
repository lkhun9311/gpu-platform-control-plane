# The jar is built outside the image with ./gradlew bootJar, so the image build needs no network and no Gradle cache.
# Pinned by digest like the Go images, so a rebuild of the same commit runs on the same base.
FROM eclipse-temurin:21-jre@sha256:29a28010cbba870b62ada5c495c258393aef8476c9ba886059de4901024bbd6b
RUN useradd --system --uid 65532 control-api
COPY build/libs/control-api-0.1.0.jar /app/control-api.jar
# The OpenTelemetry agent build.gradle pins; it runs only when JAVA_TOOL_OPTIONS=-javaagent:/app/otel/opentelemetry-javaagent.jar.
COPY build/otel/opentelemetry-javaagent.jar /app/otel/opentelemetry-javaagent.jar
USER 65532
EXPOSE 8080 9090
ENTRYPOINT ["java", "-XX:MaxRAMPercentage=75", "-jar", "/app/control-api.jar"]
