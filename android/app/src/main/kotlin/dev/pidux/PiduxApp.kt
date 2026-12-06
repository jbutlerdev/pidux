package dev.pidux

import android.app.Application
import android.app.NotificationChannel
import android.app.NotificationManager
import android.content.Context
import androidx.datastore.preferences.core.booleanPreferencesKey
import androidx.datastore.preferences.core.stringPreferencesKey
import androidx.datastore.preferences.preferencesDataStore

val Context.dataStore by preferencesDataStore(name = "pidux_settings")
val KEY_SERVER = stringPreferencesKey("server")
val KEY_TOKEN = stringPreferencesKey("token")
val KEY_CHANNEL = stringPreferencesKey("update_channel")
val KEY_MD = booleanPreferencesKey("md_render")
val KEY_SERVERS = stringPreferencesKey("servers")

class PiduxApp : Application() {
    override fun onCreate() {
        super.onCreate()
        CrashReporter.install(this)
        val nm = getSystemService(NotificationManager::class.java)
        nm.createNotificationChannel(
            NotificationChannel(CHANNEL_SESSIONS, "Agent activity", NotificationManager.IMPORTANCE_DEFAULT).apply {
                description = "Notifications when a pi agent finishes"
            }
        )
        nm.createNotificationChannel(
            NotificationChannel(CHANNEL_SERVICE, "pidux connection", NotificationManager.IMPORTANCE_MIN).apply {
                description = "Keeps the realtime connection alive"
            }
        )
    }

    companion object {
        const val CHANNEL_SESSIONS = "sessions"
        const val CHANNEL_SERVICE = "service"
        const val NOTIF_SERVICE = 1
    }
}
