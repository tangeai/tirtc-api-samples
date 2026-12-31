import java.io.File
import java.util.Properties

plugins {
    alias(libs.plugins.ktlint)
    alias(libs.plugins.android.application)
    alias(libs.plugins.jetbrains.kotlin.android)
}

val localSigningFile =
    listOf(
        project.file("local.signing.properties"),
        rootProject.file("local.signing.properties"),
    ).firstOrNull { it.isFile }

val localSigningProperties =
    Properties().apply {
        if (localSigningFile != null) {
            localSigningFile.inputStream().use { load(it) }
        }
    }

fun resolveReleaseSigningSetting(
    envAndPropName: String,
    localPropKey: String,
): Pair<String, Boolean>? {
    val fromGradle = providers.gradleProperty(envAndPropName).orNull?.trim()?.takeIf { it.isNotEmpty() }
    if (fromGradle != null) {
        return fromGradle to false
    }
    val fromEnv = providers.environmentVariable(envAndPropName).orNull?.trim()?.takeIf { it.isNotEmpty() }
    if (fromEnv != null) {
        return fromEnv to false
    }
    val fromLocal = localSigningProperties.getProperty(localPropKey)?.trim()?.takeIf { it.isNotEmpty() }
    if (fromLocal != null) {
        return fromLocal to true
    }
    return null
}

val releaseStoreFileEntry = resolveReleaseSigningSetting("TIRTC_ANDROID_RELEASE_STORE_FILE", "storeFile")
val releaseStorePassword = resolveReleaseSigningSetting("TIRTC_ANDROID_RELEASE_STORE_PASSWORD", "storePassword")?.first
val releaseKeyAlias = resolveReleaseSigningSetting("TIRTC_ANDROID_RELEASE_KEY_ALIAS", "keyAlias")?.first
val releaseKeyPassword = resolveReleaseSigningSetting("TIRTC_ANDROID_RELEASE_KEY_PASSWORD", "keyPassword")?.first
val releaseSigningValues = listOf(releaseStoreFileEntry?.first, releaseStorePassword, releaseKeyAlias, releaseKeyPassword)
val hasAnyReleaseSigning = releaseSigningValues.any { it != null }
val hasCompleteReleaseSigning = releaseSigningValues.all { it != null }
if (hasAnyReleaseSigning && !hasCompleteReleaseSigning) {
    throw GradleException(
        "Incomplete Android release signing config: set TIRTC_ANDROID_RELEASE_STORE_FILE, " +
            "TIRTC_ANDROID_RELEASE_STORE_PASSWORD, TIRTC_ANDROID_RELEASE_KEY_ALIAS, and " +
            "TIRTC_ANDROID_RELEASE_KEY_PASSWORD (or configure local.signing.properties).",
    )
}
val resolvedReleaseStoreFile =
    releaseStoreFileEntry?.let { (rawPath, fromLocalProperties) ->
        val rawFile = File(rawPath)
        val candidate =
            if (rawFile.isAbsolute) {
                rawFile
            } else if (fromLocalProperties && localSigningFile != null) {
                localSigningFile.parentFile.resolve(rawPath)
            } else {
                project.file(rawPath)
            }
        if (!candidate.isFile) {
            throw GradleException("Android release keystore file does not exist: ${candidate.path}")
        }
        candidate
    }

android {
    namespace = "com.tange.ai.tirtc.example"
    compileSdk = libs.versions.compileSdk.get().toInt()

    defaultConfig {
        applicationId = "com.tange.ai.tirtc.example"
        minSdk = libs.versions.minSdk.get().toInt()
        targetSdk = libs.versions.targetSdk.get().toInt()
        versionCode = 1
        versionName = "1.0"
    }

    signingConfigs {
        if (resolvedReleaseStoreFile != null) {
            create("release") {
                storeFile = resolvedReleaseStoreFile
                storePassword = releaseStorePassword
                keyAlias = releaseKeyAlias
                keyPassword = releaseKeyPassword
            }
        }
    }

    buildTypes {
        release {
            signingConfig =
                if (resolvedReleaseStoreFile != null) {
                    signingConfigs.getByName("release")
                } else {
                    signingConfigs.getByName("debug")
                }
            isMinifyEnabled = false
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro",
            )
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_1_8
        targetCompatibility = JavaVersion.VERSION_1_8
    }

    kotlinOptions {
        jvmTarget = "1.8"
    }
}


dependencies {
    implementation("com.tange.ai:tirtc:2.6.9")
    implementation(libs.androidx.core.ktx)
    implementation(libs.androidx.appcompat)
    implementation(libs.material)
    implementation(libs.zxing.embedded)
    testImplementation(libs.junit4)
}
