# The jar is built outside the image with ./gradlew bootJar, so the image build needs no network and no Gradle cache.
FROM eclipse-temurin:21-jre
RUN useradd --system --uid 65532 control-api
COPY build/libs/control-api-0.1.0.jar /app/control-api.jar
# The OpenTelemetry agent build.gradle pins; it runs only when JAVA_TOOL_OPTIONS=-javaagent:/app/otel/opentelemetry-javaagent.jar.
COPY build/otel/opentelemetry-javaagent.jar /app/otel/opentelemetry-javaagent.jar
USER 65532
EXPOSE 8080 9090
ENTRYPOINT ["java", "-XX:MaxRAMPercentage=75", "-jar", "/app/control-api.jar"]
