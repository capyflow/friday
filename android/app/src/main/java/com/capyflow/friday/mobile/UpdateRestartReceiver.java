package com.capyflow.friday.mobile;

import android.app.AlarmManager;
import android.app.PendingIntent;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.os.SystemClock;

/**
 * 更新完成后把小五拉起来（装完自动重启）。
 *
 * 为什么不能「装完直接重启」：安装 APK 会替换本包并**杀掉当前进程**——用户在
 * 系统安装器里点完「安装」，回到的还是新版本的新进程，此前那个负责下载的
 * 进程早就没了。所以「装完再启动」的代码根本不会执行。能跨越这次进程死亡的
 * 只有系统广播：换包完成后系统发 PACKAGE_ADDED，新版本进程收得到，由它把主
 * 界面重新拉起。
 *
 * 为什么用 AlarmManager 而不是直接 startActivity：Android 10 起后台启动
 * Activity 受限（应用刚被换包、用户不在前台，此刻直接启动会被系统拦下，
 * 表现为「装完了但小五没自己起来」）。AlarmManager 的 PendingIntent 启动不在
 * 此限，还能顺带给系统安装器留两秒收尾。
 *
 * 标记由 MainActivity 在拉起安装器前写入（KEY_RESTART_AFTER_UPDATE）：只重启
 * 「确实是刚更新完」的那一次，不把用户从 Play 商店或别的渠道升上来的包也
 * 一刀切地重启掉。
 */
public class UpdateRestartReceiver extends BroadcastReceiver {

    @Override
    public void onReceive(Context context, Intent intent) {
        if (intent == null || !Intent.ACTION_PACKAGE_ADDED.equals(intent.getAction())) return;
        // PACKAGE_ADDED 的 data 是 content://package/<包名>：只认自己这个包。
        if (intent.getData() == null
                || !context.getPackageName().equals(intent.getData().getSchemeSpecificPart())) {
            return;
        }
        // 是不是「替换已有安装」而不是「首次装上」：EXTRA_REPLACING 为真才重启。
        // 首次安装后自动把应用拉起来会莫名其妙。
        boolean isUpdate = intent.getBooleanExtra(Intent.EXTRA_REPLACING, false);
        android.content.SharedPreferences prefs =
                context.getSharedPreferences(MainActivity.PREFS, Context.MODE_PRIVATE);
        // 两个条件取或：
        //  - 标记：新壳在拉起安装器前写的，说明这次更新是应用内更新触发的；
        //  - isUpdate：老壳（升级前那一版）没有这段代码、写不了标记，但系统知道
        //    这是替换安装——靠它，第一次从旧版升上来也能自动重启。
        boolean byApp = prefs.getBoolean(MainActivity.KEY_RESTART_AFTER_UPDATE, false);
        if (!isUpdate && !byApp) return;
        // 标记用一次就清：再收到广播（比如又装了一次）不再重复重启。
        prefs.edit().remove(MainActivity.KEY_RESTART_AFTER_UPDATE).apply();

        Intent launch = new Intent(context, MainActivity.class);
        launch.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK | Intent.FLAG_ACTIVITY_CLEAR_TOP);
        PendingIntent pi = PendingIntent.getActivity(context, 0, launch,
                PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE);
        AlarmManager am = (AlarmManager) context.getSystemService(Context.ALARM_SERVICE);
        if (am == null) return;
        // 留两秒：系统安装器正在收尾，立刻启动会跟它抢前台。
        am.set(AlarmManager.ELAPSED_REALTIME, SystemClock.elapsedRealtime() + 2000, pi);
    }
}
