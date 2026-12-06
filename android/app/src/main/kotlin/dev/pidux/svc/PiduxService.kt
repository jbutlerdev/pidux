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
 * (or backgrounded), so completion notifications arrive with the app closed.
 */
class PiduxService : Service() {

    private var foregrounded = false

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        startForegroundCompat()
        PiduxRepo.startNetworkWatch(applicationContext)
        PiduxRepo.onAgentSettled = { session -> notifySettled(session) }
        PiduxRepo.start()
        return START_STICKY
    }

    private fun startForegroundCompat() {
        if (foregrounded) return
        val pi = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val notif = NotificationCompat.Builder(this, PiduxApp.CHANNEL_SERVICE)
            .setSmallIcon(R.drawable.ic_launcher_foreground)
            .setContentTitle("pidux")
            .setContentText("Connected to pi sessions")
            .setOngoing(true)
            .setContentIntent(pi)
            .build()
        ServiceCompat.startForeground(
            this, PiduxApp.NOTIF_SERVICE, notif,
            when {
                // dataSync has OS-enforced runtime limits and was observed dying with
                // ForegroundServiceDidNotStopInTimeException; a persistent socket hub is
                // exactly what specialUse exists for (no timeout).
                Build.VERSION.SDK_INT >= 34 -> ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
                Build.VERSION.SDK_INT >= 29 -> ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC
                else -> 0
            }
        )
        foregrounded = true
    }

    private fun notifySettled(session: Session) {
        val preview = PiduxRepo.previews.value[session.id] ?: "Agent finished"
        val pi = PendingIntent.getActivity(
            this, session.id.hashCode(),
            Intent(this, MainActivity::class.java).apply {
                action = Intent.ACTION_VIEW
                putExtra("open_server", session.serverId)
                putExtra("open_session", session.id)
                addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)
            },
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT
        )
        val notif = NotificationCompat.Builder(this, PiduxApp.CHANNEL_SESSIONS)
            .setSmallIcon(R.drawable.ic_launcher_foreground)
            .setContentTitle(
                if (PiduxRepo.serverConfigs.value.count { it.usable } > 1 && session.serverId.isNotBlank())
                    "${session.title} @ ${PiduxRepo.serverConfigs.value.firstOrNull { it.id == session.serverId }?.shortName ?: "?"}"
                else session.title
            )
            .setContentText(preview.replace('\n', ' ').take(120))
            .setStyle(NotificationCompat.BigTextStyle().bigText(preview))
            .setContentIntent(pi)
            .setAutoCancel(true)
            .build()
        NotificationManagerCompat.from(this).notify(session.id.hashCode(), notif)
    }

    override fun onDestroy() {
        PiduxRepo.stop()
        super.onDestroy()
    }
}
