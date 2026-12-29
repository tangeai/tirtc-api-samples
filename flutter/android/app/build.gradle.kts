import java.io.File
import java.util.Properties

plugins {
    id("com.android.application")
    id("kotlin-android")
    // The Flutter Gradle Plugin must be applied after the Android and Kotlin Gradle plugins.
    id("dev.flutter.flutter-gradle-plugin")
}

val localSigningFile =
    listOf(
        rootProject.file("local.signing.properties"),
        rootProject.file("key.properties"),
    ).firstOrNull { it.isFile }

val localSigningProperties =
    Properties().apply {
        if (localSigningFile != null) {
            localSigningFile.inputStream().use { load(it) }
        }
    }

fun resolveFlutterReleaseSigningSetting(
    envAndPropNames: List<String>,
    localPropKey: String,
): Pair<String, Boolean>? {
    for (name in envAndPropNames) {
        val fromGradle = providers.gradleProperty(name).orNull?.trim()?.takeIf { it.isNotEmpty() }
        if (fromGradle != null) {
            return fromGradle to false
        }
    }
    for (name in envAndPropNames) {
        val fromEnv = providers.environmentVariable(name).orNull?.trim()?.takeIf { it.isNotEmpty() }
        if (fromEnv != null) {
            return fromEnv to false
        }
    }
    val fromLocal = localSigningProperties.getProperty(localPropKey)?.trim()?.takeIf { it.isNotEmpty() }
    if (fromLocal != null) {
        return fromLocal to true
    }
    return null
}

val releaseStoreFileEntry =
    resolveFlutterReleaseSigningSetting(
        listOf(
            "TIRTC_FLUTTER_ANDROID_RELEASE_STORE_FILE",
            "TIRTC_FLUTTER_ANDROID_INTERNAL_RELEASE_KEYSTORE",
        ),
        "storeFile",
    )
val releaseStorePassword =
    resolveFlutterReleaseSigningSetting(
        listOf("TIRTC_FLUTTER_ANDROID_RELEASE_STORE_PASSWORD"),
        "storePassword",
    )?.first
val releaseKeyAlias =
    resolveFlutterReleaseSigningSetting(
        listOf("TIRTC_FLUTTER_ANDROID_RELEASE_KEY_ALIAS"),
        "keyAlias",
    )?.first
val releaseKeyPassword =
    resolveFlutterReleaseSigningSetting(
        listOf("TIRTC_FLUTTER_ANDROID_RELEASE_KEY_PASSWORD"),
        "keyPassword",
    )?.first
val releaseSigningValues = listOf(releaseStoreFileEntry?.first, releaseStorePassword, releaseKeyAlias, releaseKeyPassword)
val hasAnyReleaseSigning = releaseSigningValues.any { it != null }
val hasCompleteReleaseSigning = releaseSigningValues.all { it != null }
if (hasAnyReleaseSigning && !hasCompleteReleaseSigning) {
    throw GradleException(
        "Incomplete Flutter Android release signing config: set " +
            "TIRTC_FLUTTER_ANDROID_RELEASE_STORE_FILE, TIRTC_FLUTTER_ANDROID_RELEASE_STORE_PASSWORD, " +
            "TIRTC_FLUTTER_ANDROID_RELEASE_KEY_ALIAS, and TIRTC_FLUTTER_ANDROID_RELEASE_KEY_PASSWORD " +
            "(or configure local.signing.properties / key.properties).",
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
                rootProject.file(rawPath)
            }
        if (!candidate.isFile) {
            throw GradleException("Flutter Android release keystore file does not exist: ${candidate.path}")
        }
        candidate
    }

android {
    namespace = "com.tange.ai.tirtc_example"
    compileSdk = flutter.compileSdkVersion
    ndkVersion = "28.2.13676358"

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    kotlinOptions {
        jvmTarget = JavaVersion.VERSION_17.toString()
    }

    defaultConfig {
        // TODO: Specify your own unique Application ID (https://developer.android.com/studio/build/application-id.html).
        applicationId = "com.tange.ai.tirtc_example"
        // You can update the following values to match your application needs.
        // For more information, see: https://flutter.dev/to/review-gradle-config.
        minSdk = flutter.minSdkVersion
        targetSdk = flutter.targetSdkVersion
        versionCode = flutter.versionCode
        versionName = flutter.versionName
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
            ndk.abiFilters.clear()
            ndk.abiFilters.addAll(listOf("arm64-v8a"))
        }
        debug {
            ndk.abiFilters.clear()
            ndk.abiFilters.addAll(listOf("arm64-v8a"))
        }
    }

    packaging {
        jniLibs {
            excludes += setOf("lib/armeabi-v7a/**", "lib/x86/**")
        }
    }
}

flutter {
    source = "../.."
}
