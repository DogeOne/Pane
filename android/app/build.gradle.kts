import java.util.Properties

plugins {
    alias(libs.plugins.app)
    alias(libs.plugins.compose)
    alias(libs.plugins.ksp)
}

// Select one complete source. Never combine partial CI credentials with a local key.
val signingKeys = mapOf(
    "storeFile" to "PANE_KEYSTORE_PATH",
    "storePassword" to "PANE_KEYSTORE_PASSWORD",
    "keyAlias" to "PANE_KEY_ALIAS",
    "keyPassword" to "PANE_KEY_PASSWORD",
)
val signingFile = rootProject.file("keystore.properties")
val credentials = when {
    signingKeys.values.any { providers.environmentVariable(it).isPresent } ->
        signingKeys.mapValues { providers.environmentVariable(it.value).orNull }
    signingFile.exists() -> {
        val props = Properties().apply { signingFile.inputStream().use { load(it) } }
        signingKeys.keys.associateWith { props.getProperty(it) }
    }
    else -> null
}

android {
    namespace = "dev.pane.app"
    compileSdk = 37
    buildToolsVersion = "36.0.0"
    defaultConfig {
        applicationId = "dev.pane.app"
        minSdk = 28
        targetSdk = 37
        versionCode = 10301
        versionName = "1.3.1"
    }
    val releaseKey = credentials?.let { values ->
        fun required(key: String) = values[key]?.takeIf { it.isNotBlank() }
            ?: throw GradleException("Incomplete release signing: missing $key (${signingKeys[key]}).")
        signingConfigs.create("release") {
            storeFile = rootProject.file(required("storeFile"))
            storePassword = required("storePassword")
            keyAlias = required("keyAlias")
            keyPassword = required("keyPassword")
            if (storeFile?.isFile != true) throw GradleException("Release keystore file does not exist: $storeFile")
        }
    }
    buildTypes {
        release {
            signingConfig = releaseKey
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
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

// A packaging override applies only to the release variant.
androidComponents.onVariants(androidComponents.selector().withBuildType("release")) { variant ->
    providers.gradleProperty("paneReleaseVersion").orNull?.let { name ->
        variant.outputs.forEach { it.versionName.set(name) }
    }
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
    implementation(libs.webrtc)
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
