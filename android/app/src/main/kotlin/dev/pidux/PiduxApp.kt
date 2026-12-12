package dev.pidux

import android.app.Application
import dev.pidux.repo.PiduxRepo
import android.app.NotificationChannel
import android.app.NotificationManager
import android.content.Context
import androidx.datastore.preferences.core.booleanPreferencesKey
import androidx.datastore.preferences.core.intPreferencesKey
import androidx.datastore.preferences.core.stringPreferencesKey
import androidx.datastore.preferences.preferencesDataStore

val Context.dataStore by preferencesDataStore(name = "pidux_settings")
val KEY_SERVER = stringPreferencesKey("server")
val KEY_TOKEN = stringPreferencesKey("token")
val KEY_CHANNEL = stringPreferencesKey("update_channel")
val KEY_DAEMON_CHANNEL = stringPreferencesKey("daemon_update_channel")
val KEY_MD = booleanPreferencesKey("md_render")
val KEY_SERVERS = stringPreferencesKey("servers")

// Notification policy (phase 1): per-event on/off + urgency. Urgency maps
// to a channel importance, so the OS settings screen stays the fine-grain
// dial (sound, peeking) while the app offers a coarse, understandable pick.
val KEY_NOTIF_DONE = booleanPreferencesKey("notif_done")
val KEY_NOTIF_INPUT = booleanPreferencesKey("notif_input")
val KEY_NOTIF_ERROR = booleanPreferencesKey("notif_error")
val KEY_URG_DONE = intPreferencesKey("urg_done")       // 0 silent 1 normal 2 urgent
val KEY_URG_INPUT = intPreferencesKey("urg_input")
val KEY_URG_ERROR = intPreferencesKey("urg_error")

// chat palette overrides (Display options): hex strings (#RRGGBB),
// absent/null = follow the Material theme
val KEY_COL_USER_BUBBLE = stringPreferencesKey("col_user_bubble")
val KEY_COL_USER_LINK = stringPreferencesKey("col_user_link")
val KEY_COL_ASST_BUBBLE = stringPreferencesKey("col_asst_bubble")
val KEY_COL_ASST_LINK = stringPreferencesKey("col_asst_link")
val KEY_COL_CHAT_BG = stringPreferencesKey("col_chat_bg")

// Text-to-speech (Settings → Voice). Off by default; the server/token
// fields only appear once enabled.
val KEY_TTS_ENABLED = booleanPreferencesKey("tts_enabled")
val KEY_TTS_URL = stringPreferencesKey("tts_url")
val KEY_TTS_TOKEN = stringPreferencesKey("tts_token")
val KEY_TTS_PREFETCH = booleanPreferencesKey("tts_prefetch")
val KEY_TTS_VOICE = stringPreferencesKey("tts_voice")
val KEY_TTS_SPEED = androidx.datastore.preferences.core.floatPreferencesKey("tts_speed")
val KEY_TTS_REWRITE = booleanPreferencesKey("tts_rewrite")
val KEY_TTS_CACHE_N = androidx.datastore.preferences.core.intPreferencesKey("tts_cache_n")
val KEY_TTS_REWRITE_PROMPT = stringPreferencesKey("tts_rewrite_prompt")
val KEY_TTS_CFG = stringPreferencesKey("tts_cfg_json")

// Quick access targets: where the lock-screen / launcher / Assistant
// buttons land. prompt: "new" | "recent" | "<serverId>::<sessionId>";
// call: "auto" | "<serverId>" | "<serverId>::<sessionId>" (serverId may
// itself contain slashes, hence the :: separator).
val KEY_QA_PROMPT = stringPreferencesKey("qa_prompt")
val KEY_QA_CALL = stringPreferencesKey("qa_call")
val KEY_NOTIF_CFG = stringPreferencesKey("notif_cfg_json")
val KEY_PALETTE_CFG = stringPreferencesKey("palette_cfg_json")
val KEY_MDRENDER_CFG = stringPreferencesKey("mdrender_cfg")

class PiduxApp : Application() {
    override fun onCreate() {
        super.onCreate()
        CrashReporter.install(this)
        PiduxRepo.attach(this)
        val nm = getSystemService(NotificationManager::class.java)
        nm.createNotificationChannel(
            NotificationChannel(CHANNEL_SESSIONS, "Agent done", NotificationManager.IMPORTANCE_DEFAULT).apply {
                description = "Notifications when a pi agent finishes"
            }
        )
        nm.createNotificationChannel(
            NotificationChannel(CHANNEL_URGENT, "Urgent", NotificationManager.IMPORTANCE_HIGH).apply {
                description = "Urgent extension notifications"
            }
        )
        nm.createNotificationChannel(
            NotificationChannel(CHANNEL_QUIET, "Quiet", NotificationManager.IMPORTANCE_LOW).apply {
                description = "Silent extension notifications (no sound, no heads-up)"
            }
        )
        nm.createNotificationChannel(
            // IMPORTANCE_MIN was invisible on the lock screen (min rides the
            // shade only) — the Voice call / New prompt actions are
            // lock-screen entry points, so this channel must at least be
            // LOW. New id because channel settings are frozen after
            // creation; the old channel is deleted on every start.
            NotificationChannel(CHANNEL_SERVICE, "pidux connection", NotificationManager.IMPORTANCE_LOW).apply {
                description = "Keeps the realtime connection alive + lock-screen quick access"
                setLockscreenVisibility(android.app.Notification.VISIBILITY_PUBLIC)
                setShowBadge(false)
            }
        )
        nm.deleteNotificationChannel("service") // pre-lockscreen channel
    }

    companion object {
        const val CHANNEL_SESSIONS = "sessions"
        const val CHANNEL_URGENT = "urgent"
        const val CHANNEL_QUIET = "quiet"
        const val CHANNEL_SERVICE = "service_v2"
        const val NOTIF_SERVICE = 1
    }
}
