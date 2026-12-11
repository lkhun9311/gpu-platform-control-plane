package io.github.lkhun9311.gpuaas.billing

import com.tngtech.archunit.core.importer.ClassFileImporter
import com.tngtech.archunit.core.importer.ImportOption
import com.tngtech.archunit.lang.syntax.ArchRuleDefinition.noClasses
import org.junit.jupiter.api.Test

/**
 * The rules of money live in plain code: the rating, exchange and instance-cost core knows no framework, transport or
 * database, so each rule is tested without them and cannot be bent by an adapter.
 * Unlike the control API's ArchitectureTest, nothing is frozen: billing starts with no violation, so any is a failure.
 */
class ArchitectureTest {

    @Test
    fun `the money core depends on no framework, transport or database`() {
        val classes = ClassFileImporter().withImportOption(ImportOption.Predefined.DO_NOT_INCLUDE_TESTS)
            .importPackages("io.github.lkhun9311.gpuaas.billing")
        noClasses().that().resideInAnyPackage("..billing.rating", "..billing.fx", "..billing.infracost")
            .should().dependOnClassesThat().resideInAnyPackage(
                "org.springframework..", "io.grpc..", "com.google.protobuf..", "java.sql..", "com.fasterxml..",
                "..billing.batch..", "..billing.persistence..", "..billing.web..", "..billing.controlapi..",
            )
            .because("the rating rules must be testable, and true, without any adapter")
            .check(classes)
    }
}
