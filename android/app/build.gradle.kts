plugins {
    alias(libs.plugins.app)
    alias(libs.plugins.compose)
    alias(libs.plugins.ksp)
}

android {
    namespace = "dev.pane.app"
    compileSdk = 37
    buildToolsVersion = "36.0.0"
    defaultConfig {
        applicationId = "dev.pane.app"
        minSdk = 28
        targetSdk = 37
        versionCode = 1
        versionName = "0.1"
    }
    buildFeatures { compose = true }
    // The service integration tests use Media3's actual notification provider and resources.
    testOptions.unitTests.isIncludeAndroidResources = true
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    packaging.resources.excludes += setOf("META-INF/versions/**", "META-INF/DEPENDENCIES")
}

ksp { arg("room.schemaLocation", file("schemas").absolutePath) }
dependencyLocking { lockAllConfigurations() }

// Resolve Robolectric's JDK 17 SDK through Gradle, including in offline builds.
val testSdk = configurations.create("testSdk") { isTransitive = false }
val stageTestSdk = tasks.register<Copy>("stageTestSdk") {
    from(testSdk)
    into(layout.buildDirectory.dir("test-sdk"))
}
tasks.withType<Test>().configureEach {
    dependsOn(stageTestSdk)
    // A fixture-only change must invalidate Gradle's up-to-date test result.
    inputs.file(file("../../shared/vectors/v1-interop.json"))
    systemProperty("robolectric.dependency.dir", layout.buildDirectory.dir("test-sdk").get().asFile)
    maxHeapSize = "1536m"
    testLogging { events("passed", "failed", "skipped") }
}

dependencies {
    implementation(libs.media3.common)
    implementation(libs.media3.datasource)
    implementation(libs.media3.exoplayer)
    implementation(libs.media3.hls)
    implementation(libs.media3.ui)
    implementation(libs.media3.session)
    implementation(libs.camera.camera2)
    implementation(libs.camera.lifecycle)
    implementation(libs.camera.view)
    implementation(libs.zxing)
    implementation(libs.activity)
    implementation(libs.fragment)
    implementation(libs.material3)
    implementation(libs.biometric)
    implementation(libs.room)
    ksp(libs.processor)
    implementation(libs.okhttp)
    implementation(libs.bcpkix)
    implementation(libs.bctls)
    implementation(libs.gson)
    implementation(libs.jcs)
    testImplementation(libs.junit)
    testImplementation(libs.mockserver)
    testImplementation(libs.robolectric) { exclude(group = "org.bouncycastle") }
    testSdk(libs.android35)
}
