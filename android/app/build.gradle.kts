import java.text.SimpleDateFormat
import java.util.Date

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
    id("org.jetbrains.kotlin.plugin.compose")
    id("org.jetbrains.kotlin.plugin.serialization")
}

android {
    namespace = "dev.pidux"
    compileSdk = 35

    defaultConfig {
        applicationId = "dev.pidux"
        minSdk = 26
        targetSdk = 35
        versionCode = 100
        versionName = "1.5.90"
    }

    signingConfigs {
        // Shared debug keystore (checked in deliberately): every debug build,
        // local or CI, signs identically so rolling main builds install over
        // each other. Production releases use the optional key below.
        getByName("debug") {
            storeFile = file("debug.keystore")
            storePassword = "android"
            keyAlias = "androiddebugkey"
            keyPassword = "android"
        }

        // Production signing is optional: pass -PpiduxKeystore=<path>
        // -PpiduxKeystorePassword=... -PpiduxKeyAlias=... -PpiduxKeyPassword=...
        // (CI wires these from repository secrets). Without them the release
        // APK is signed with the debug key so it stays installable.
        val ks = providers.gradleProperty("piduxKeystore").orNull
        if (ks != null) {
            create("release") {
                storeFile = file(ks)
                storePassword = providers.gradleProperty("piduxKeystorePassword").get()
                keyAlias = providers.gradleProperty("piduxKeyAlias").get()
                keyPassword = providers.gradleProperty("piduxKeyPassword").get()
            }
        }
    }

    buildTypes {
        release {
            // R8 is the whole size game: unshrunk Compose builds ship ~60 MB
            // of DEX (docs/BACKLOG.md item 6). Minify + resource shrink
            // roughly halves the APK; rules cover kotlinx-serialization
            // (generated serializers, enum names) which R8 cannot see.
            isMinifyEnabled = true
            isShrinkResources = true
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
            signingConfig = signingConfigs.findByName("release") ?: signingConfigs.getByName("debug")
        }
    }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    kotlinOptions { jvmTarget = "17" }
    buildFeatures {
        compose = true
        buildConfig = true
    }

    defaultConfig {
        buildConfigField("String", "GIT_HASH", gitHash())
        buildConfigField("String", "BUILD_TIME", buildTime())
        buildConfigField("String", "GH_REPO", "\"jbutlerdev/pidux\"")
    }
}

fun gitHash(): String = try {
    val p = ProcessBuilder("git", "rev-parse", "--short", "HEAD")
        .directory(rootDir).redirectErrorStream(true).start()
    "\"" + p.inputStream.bufferedReader().readText().trim().ifBlank { "unknown" } + "\""
} catch (_: Exception) { "\"unknown\"" }

fun buildTime(): String =
    "\"" + SimpleDateFormat("yyyy-MM-dd HH:mm").format(Date()) + "\""

dependencies {
    val composeBom = platform("androidx.compose:compose-bom:2024.12.01")
    implementation(composeBom)

    implementation("androidx.core:core-ktx:1.15.0")
    implementation("androidx.activity:activity-compose:1.10.1")
    implementation("androidx.lifecycle:lifecycle-runtime-compose:2.8.7")
    implementation("androidx.lifecycle:lifecycle-viewmodel-compose:2.8.7")
    implementation("androidx.navigation:navigation-compose:2.8.6")
    implementation("androidx.webkit:webkit:1.12.1")
    implementation("androidx.datastore:datastore-preferences:1.1.2")

    implementation("androidx.compose.ui:ui")
    implementation("androidx.compose.material3:material3")
    implementation("androidx.compose.material:material-icons-extended")
    implementation("androidx.compose.ui:ui-tooling-preview")
    debugImplementation("androidx.compose.ui:ui-tooling")

    implementation("com.squareup.okhttp3:okhttp:4.12.0")
    implementation("org.jetbrains.kotlinx:kotlinx-serialization-json:1.7.3")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.9.0")

    implementation("androidx.work:work-runtime-ktx:2.10.0")
    implementation("io.noties.markwon:core:4.6.2")
    implementation("io.noties.markwon:ext-tables:4.6.2")
}
