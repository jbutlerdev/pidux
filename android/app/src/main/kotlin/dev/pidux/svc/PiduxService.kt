package dev.pidux.svc

import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.app.ServiceCompat
import dev.pidux.MainActivity
import dev.pidux.PiduxApp
import dev.pidux.R
import dev.pidux.api.Session
import dev.pidux.repo.PiduxRepo
import android.app.Service
import android.os.IBinder

/**
 * Foreground service owning the realtime websocket while the app is running
 * (or backgrounded), so notifications arrive with the app closed. Which
 * events notify at all (done / needs-input / error) is the user's per-event
 * policy; urgency picks the channel, i.e. the OS sound/peek behaviour.
 */
class PiduxService : Service() {

    private var foregrounded = false

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        startForegroundCompat()
        PiduxRepo.startNetworkWatch(applicationContext)
        PiduxRepo.onAgentSettled = { s -> notifyDone(s) }
        PiduxRepo.onNeedsInput = { id -> notifyInput(id) }
        PiduxRepo.onSessionError = { id -> notifyError(id) }
        PiduxRepo.onExtensionNotify = { id, msg, urg -> notifyExtension(id, msg, urg) }
        PiduxRepo.start()
        return START_STICKY
    }

    private fun launchFor(action: String) = PendingIntent.getActivity(
        this, action.hashCode(),
        Intent(this, MainActivity::class.java).putExtra("pidux_action", action),
        PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT,
    )

    private fun startForegroundCompat() {
        if (foregrounded) return
        val pi = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val notif = NotificationCompat.Builder(this, PiduxApp.CHANNEL_SERVICE)
            .setSmallIcon(R.drawable.ic_launcher_small)
            .setContentTitle("pidux")
            .setContentText("Connected to pi sessions")
            .setOngoing(true)
            .setVisibility(NotificationCompat.VISIBILITY_PUBLIC)
            .setContentIntent(pi)
            // Lock-screen quick access: these ride the persistent service
            // notification, so the agent is one tap (+ PIN) away without
            // opening the app first.
            .addAction(0, "Voice call", launchFor("call"))
            .addAction(0, "New prompt", launchFor("prompt"))
            .build()
        ServiceCompat.startForeground(
            this, PiduxApp.NOTIF_SERVICE, notif,
            when {
                // dataSync has OS-enforced runtime limits and was observed dying with
                // ForegroundServiceDidNotStopInTimeException; a persistent socket hub is
                // exactly what specialUse exists for (no timeout).
                Build.VERSION.SDK_INT >= 34 -> ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
                // manifest declares specialUse only; the subset check applies on
                // API 30-33 too, so DATA_SYNC crashed service start on Android 11-13
                Build.VERSION.SDK_INT >= 29 -> ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
                else -> 0
            }
        )
        foregrounded = true
    }

    // --- policy-driven notifications ---------------------------------------

    private fun notifyDone(s: Session) {
        val p = PiduxRepo.notifPolicy.value
        if (!p.done || viewing(s.id)) return
        post(s.id, s.serverId, channelFor(p.urgDone), titleFor(s),
            PiduxRepo.previews.value[s.id] ?: "Agent finished")
    }

    private fun notifyInput(id: String) {
        val p = PiduxRepo.notifPolicy.value
        if (!p.input || viewing(id)) return
        val s = sessionFor(id) ?: return
        post(id, s.serverId, channelFor(p.urgInput), titleFor(s),
            "Waiting for your input — open pidux to answer")
    }

    private fun notifyError(id: String) {
        val p = PiduxRepo.notifPolicy.value
        if (!p.error || viewing(id)) return
        val s = sessionFor(id) ?: return
        post(id, s.serverId, channelFor(p.urgError), titleFor(s),
            "Agent process exited unexpectedly")
    }

    /** Extension-initiated notify (cron check-ins, subagent milestones).
     *  Not policy-gated: the extension explicitly asked to reach the user;
     *  urgency still decides how loud. */
    private fun notifyExtension(id: String?, msg: String, urg: Int) {
        if (viewing(id)) return
        val s = id?.let { sessionFor(it) }
        val serverId = s?.serverId ?: ""
        post(id ?: msg.hashCode().toString(), serverId, channelFor(urg),
            if (s != null) titleFor(s) else "pidux", msg)
    }

    /** The user is looking at this exact chat on a resumed app — the in-app
     *  surface already shows whatever happened; don't double-report. */
    private fun viewing(id: String?): Boolean =
        id != null && PiduxRepo.appResumed && PiduxRepo.openSession?.second == id

    private fun sessionFor(id: String): Session? =
        PiduxRepo.sessions.value.find { it.id == id }
            ?: PiduxRepo.archivedSessions.value.find { it.id == id }

    private fun channelFor(urgency: Int): String = when (urgency) {
        0 -> PiduxApp.CHANNEL_QUIET      // silent: no sound, no heads-up
        2 -> PiduxApp.CHANNEL_URGENT     // heads-up + sound
        else -> PiduxApp.CHANNEL_SESSIONS
    }

    private fun titleFor(s: Session): String {
        val cfgs = PiduxRepo.serverConfigs.value
        return if (cfgs.count { it.usable } > 1 && s.serverId.isNotBlank())
            "${s.title} @ ${cfgs.firstOrNull { it.id == s.serverId }?.shortName ?: "?"}"
        else s.title
    }

    private fun post(id: String, serverId: String, channel: String, title: String, body: String) {
        val pi = PendingIntent.getActivity(
            this, id.hashCode(),
            Intent(this, MainActivity::class.java).apply {
                action = Intent.ACTION_VIEW
                putExtra("open_server", serverId)
                putExtra("open_session", id)
                addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)
            },
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val notif = NotificationCompat.Builder(this, channel)
            .setSmallIcon(R.drawable.ic_launcher_small)
            .setContentTitle(title)
            .setContentText(body.replace('\n', ' ').take(120))
            .setStyle(NotificationCompat.BigTextStyle().bigText(body))
            .setContentIntent(pi)
            .setAutoCancel(true)
            .build()
        // one live notification per session: newer events replace older ones
        NotificationManagerCompat.from(this).notify(id.hashCode(), notif)
    }

    override fun onDestroy() {
        PiduxRepo.onAgentSettled = null
        PiduxRepo.onNeedsInput = null
        PiduxRepo.onSessionError = null
        PiduxRepo.onExtensionNotify = null
        PiduxRepo.stop()
        super.onDestroy()
    }
}
