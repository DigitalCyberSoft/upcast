package io.dcs.upcast;

import android.app.Activity;
import android.app.DownloadManager;
import android.content.Context;
import android.content.Intent;
import android.content.SharedPreferences;
import android.graphics.Color;
import android.os.Environment;
import android.graphics.drawable.GradientDrawable;
import android.net.Uri;
import android.net.wifi.WifiManager;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.provider.Settings;
import android.text.InputType;
import android.util.TypedValue;
import android.view.KeyEvent;
import android.view.View;
import android.view.WindowManager;
import android.webkit.WebSettings;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.Button;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.net.DatagramPacket;
import java.net.HttpURLConnection;
import java.net.InetAddress;
import java.net.MulticastSocket;
import java.net.URL;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

// Upcast Android TV app. A thin WebView that loads the receiver from an Upcast
// server on the LAN. Servers are DISCOVERED (the server's UDP multicast probe
// responder, group 238.255.255.250:5557 -> {"event":"probeResponse","name":..});
// the chosen one is remembered. No baked-in address. The MENU key reopens the
// picker to switch servers; the receiver's Settings shows the connected host.
// While the receiver shows, the app keeps probing (every PEER_SCAN_MS) and lists
// every server it hears to the page (UpcastApp.servers()), which merges their
// libraries into one view and tracks watch state on the server holding each title.
public class MainActivity extends Activity {
    static final int PORT = 5557;
    static final String GROUP = "238.255.255.250";
    static final String PREFS = "upcast";
    static final String K_IP = "server_ip", K_NAME = "server_name";

    final Handler ui = new Handler(Looper.getMainLooper());
    WebView web;
    boolean webShowing = false;
    String curName = "";
    String curIp = "";

    // ---------- every server on the network (the page merges their libraries) ----------
    static final long PEER_SCAN_MS = 60_000, PEER_KEEP_MS = 30 * 60_000;
    final Map<String, Object[]> peerSeen = new LinkedHashMap<>();  // ip -> {name, last answered ms}
    volatile String serversJson = "[]";
    int scanGen = 0;  // bumped on every start/stop, so only the newest scan loop reschedules itself
    String serversJson() { return serversJson; }
    static final String K_PEERS = "peers";
    static final String K_PAGE = "page_prefs"; // the receiver page's settings (AppBridge.prefs)

    // ---------- newest server: the receiver comes from whichever serves the latest ----------
    // GET /app-version on each server: receiverCommit, the unix time of the receiver it serves, and
    // the app it offers (kept in updates). A server too old to answer counts as commit 0, so any
    // newer one wins.
    Updates updates;
    static String apkOn(String ip) { return "http://" + ip + ":" + PORT + "/get.apk"; }
    Long fetchVersion(String ip) {
        HttpURLConnection c = null;
        try {
            c = (HttpURLConnection) new URL("http://" + ip + ":" + PORT + "/app-version?keystoneId=receiver&keystoneVersion=2").openConnection();
            c.setConnectTimeout(1500);
            c.setReadTimeout(1500);
            if (c.getResponseCode() != 200) return 0L;   // reachable, predates /app-version
            InputStream in = c.getInputStream();
            byte[] buf = new byte[4096]; int n, tot = 0;
            while ((n = in.read(buf, tot, buf.length - tot)) > 0 && tot < buf.length) tot += n;
            JSONObject j = new JSONObject(new String(buf, 0, tot));
            updates.offer(apkOn(ip), j.optLong("apkVersionCode"), j.optString("apkVersion"));
            return j.optLong("receiverCommit", 0);
        } catch (Exception e) {
            updates.offer(apkOn(ip), 0, "");
            return null;  // not reachable
        } finally {
            if (c != null) c.disconnect();
        }
    }
    // Versions of every ip, fetched in parallel (one dead address costs at most the timeout).
    Map<String, Long> fetchVersions(List<String> ips) {
        final Map<String, Long> out = new LinkedHashMap<>();
        List<Thread> ts = new ArrayList<>();
        for (final String ip : ips) {
            Thread t = new Thread(() -> { Long v = fetchVersion(ip); synchronized (out) { if (v != null) out.put(ip, v); } });
            ts.add(t); t.start();
        }
        for (Thread t : ts) { try { t.join(2000); } catch (InterruptedException e) {} }
        synchronized (out) { return new LinkedHashMap<>(out); }
    }
    // The reachable server serving the newest receiver; prefer (the saved one) wins a tie.
    static String newest(Map<String, Long> vers, String prefer) {
        String best = null; long bestC = -1;
        if (prefer != null && vers.containsKey(prefer)) { best = prefer; bestC = vers.get(prefer); }
        for (Map.Entry<String, Long> e : vers.entrySet()) if (e.getValue() > bestC) { best = e.getKey(); bestC = e.getValue(); }
        return best;
    }
    String nameOf(String ip) { synchronized (peerSeen) { Object[] v = peerSeen.get(ip); return v != null ? (String) v[0] : ip; } }
    // withSeen: the saved form, which keeps when each server last answered.
    String peersJson(boolean withSeen) {
        JSONArray a = new JSONArray();
        synchronized (peerSeen) {
            for (Map.Entry<String, Object[]> e : peerSeen.entrySet()) {
                try {
                    JSONObject o = new JSONObject().put("ip", e.getKey()).put("name", (String) e.getValue()[0]).put("port", PORT);
                    if (withSeen) o.put("seen", (Long) e.getValue()[1]);
                    a.put(o);
                } catch (Exception ex) {}
            }
        }
        return a.toString();
    }
    // The servers heard before this launch, so the first page load already merges them instead of
    // waiting for a scan (and a lost probe reply cannot hide a server right after a restart).
    void loadPeers() {
        try {
            JSONArray a = new JSONArray(getSharedPreferences(PREFS, MODE_PRIVATE).getString(K_PEERS, "[]"));
            long t = System.currentTimeMillis();
            synchronized (peerSeen) {
                for (int i = 0; i < a.length(); i++) {
                    JSONObject o = a.getJSONObject(i);
                    long seen = o.optLong("seen", 0);
                    if (t - seen <= PEER_KEEP_MS) peerSeen.put(o.getString("ip"), new Object[]{o.optString("name", ""), seen});
                }
            }
            serversJson = peersJson(false);
        } catch (Exception e) {
            serversJson = "[]";
        }
    }
    // Called from the page, on the WebView's bridge thread.
    String pagePrefs() { return getSharedPreferences(PREFS, MODE_PRIVATE).getString(K_PAGE, ""); }
    void savePagePrefs(String json) { getSharedPreferences(PREFS, MODE_PRIVATE).edit().putString(K_PAGE, json).apply(); }
    void startPeerScan() { ui.post(() -> { scanGen++; scanPeers(scanGen); }); }
    void stopPeerScan() { ui.post(() -> scanGen++); }
    void scanPeers(final int gen) {
        if (gen != scanGen) return;
        new Thread(() -> {
            List<String[]> found = discover(2500);
            // A server stays listed for PEER_KEEP_MS after it last answered, and the connected one
            // always does: multicast is lossy (a router can stop forwarding the probe group to a
            // host), so one missed scan must not drop a server and every title it holds. The page
            // checks each one over HTTP and leaves out any that does not answer.
            long t = System.currentTimeMillis();
            synchronized (peerSeen) {
                for (String[] sv : found) { peerSeen.put(sv[0], new Object[]{sv[1], t}); }
                if (curIp != null && !curIp.isEmpty() && !peerSeen.containsKey(curIp)) peerSeen.put(curIp, new Object[]{curName, t});
                if (curIp != null && !curIp.isEmpty()) peerSeen.get(curIp)[1] = t;
                peerSeen.entrySet().removeIf(e -> t - (Long) e.getValue()[1] > PEER_KEEP_MS);
            }
            List<String> ips;
            synchronized (peerSeen) { ips = new ArrayList<>(peerSeen.keySet()); }
            new Thread(() -> updates.askGithubIfDue()).start();   // of its own: without internet it can take a while
            final Map<String, Long> vers = fetchVersions(ips);
            final String best = newest(vers, curIp);
            final String now = peersJson(false);
            getSharedPreferences(PREFS, MODE_PRIVATE).edit().putString(K_PEERS, peersJson(true)).apply();
            final boolean changed = !now.equals(serversJson);
            serversJson = now;
            ui.post(() -> {
                // A server appeared or left: the page re-merges now instead of at its next poll.
                if (changed && webShowing && web != null) {
                    web.evaluateJavascript("(function(){try{if(typeof window.UPCAST_SERVERS_CHANGED==='function')window.UPCAST_SERVERS_CHANGED();}catch(e){}})()", null);
                }
                // A server now serves a newer receiver than this page's: move to it, but only while
                // nothing is playing (the page says so; an older page without the hook is never moved).
                if (best != null && !best.equals(curIp) && webShowing && web != null) {
                    final String from = curIp;
                    web.evaluateJavascript("(function(){try{return typeof window.UPCAST_CAN_SWITCH==='function'&&window.UPCAST_CAN_SWITCH()?'yes':'no';}catch(e){return 'no';}})()", v -> {
                        if (v != null && v.contains("yes") && from.equals(curIp) && webShowing) loadReceiver(best, nameOf(best));
                    });
                }
                ui.postDelayed(() -> scanPeers(gen), PEER_SCAN_MS);
            });
        }).start();
    }
    @Override protected void onCreate(Bundle s) {
        super.onCreate(s);
        captureDeepLink(getIntent()); // a link that started the app is played as soon as the receiver is up
        // No FLAG_KEEP_SCREEN_ON for the app's whole life: held from here it kept the TV from ever
        // starting its screensaver or going to sleep, even idle on the browse screen. The
        // receiver holds the screen on only while a video plays (setKeepAwake, a renewed lease).
        WebView.setWebContentsDebuggingEnabled(true);
        loadPeers();
        SharedPreferences p = getSharedPreferences(PREFS, MODE_PRIVATE);
        updates = new Updates(p, versionCode());
        final String ip = p.getString(K_IP, null);
        final String name = p.getString(K_NAME, "");
        message("Connecting...");
        // The receiver loads from whichever server serves the NEWEST one, among the
        // saved server and those heard before; the saved one wins a tie. None answering: search.
        final List<String> cands = new ArrayList<>();
        if (ip != null) cands.add(ip);
        synchronized (peerSeen) { for (String k : peerSeen.keySet()) if (!cands.contains(k)) cands.add(k); }
        if (cands.isEmpty()) { openPicker(); return; }
        new Thread(() -> {
            final String best = newest(fetchVersions(cands), ip);
            ui.post(() -> {
                if (best == null) connectAny();
                else loadReceiver(best, best.equals(ip) ? name : nameOf(best));
            });
        }).start();
    }

    @Override protected void onStart() { super.onStart(); if (webShowing) startPeerScan(); }
    @Override protected void onStop() { stopPeerScan(); super.onStop(); }

    @Override protected void onNewIntent(Intent intent) {
        super.onNewIntent(intent);
        setIntent(intent);          // so a later getIntent() (e.g. after a config change) still sees it
        captureDeepLink(intent);
    }

    // ---------- deep links: upcast://play?path=<media path or basename>&seconds=<n> ----------
    // Anyone who can start an activity on this device can hand the TV a title to play: adb, a QR
    // code, a script, and a launcher card that can send an intent. The app does not need the
    // position: the receiver asks the server, whose progress store already knows where the title
    // was left (seconds= is for the cases that want to override it).
    //
    // Delivery polls for window.UPCAST_DEEP_LINK instead of hooking onPageFinished, because the
    // WebViewClient must stay a plain `new WebViewClient()`: build-tools 34's r8 cannot dex a nested
    // class from this JDK, and an anonymous subclass is one. The poll also covers the page being
    // reloaded (the TV reloads the receiver when the server is upgraded) and a link arriving while
    // the app is still on the server picker.
    String deepLinkArg = null;  // the JS argument list, held until the page takes it
    int deepLinkTries = 0;

    void captureDeepLink(Intent intent) {
        if (intent == null || !Intent.ACTION_VIEW.equals(intent.getAction())) return;
        Uri u = intent.getData();
        if (u == null) return;
        String path = u.getQueryParameter("path");
        if (path == null || path.isEmpty()) path = u.getQueryParameter("mediaId");
        if (path == null || path.isEmpty()) return;
        // seconds= is parsed here, never interpolated: a link is untrusted input, and this string
        // ends up in evaluateJavascript.
        double secs = -1;
        String v = u.getQueryParameter("seconds");
        if (v != null && !v.isEmpty()) {
            try { secs = Double.parseDouble(v); } catch (Exception e) { secs = -1; }
        }
        if (Double.isNaN(secs) || Double.isInfinite(secs)) secs = -1;
        deepLinkArg = JSONObject.quote(path) + "," + (secs >= 0 ? Double.toString(secs) : "null");
        deepLinkTries = 0;
        deliverDeepLink();
    }

    void deliverDeepLink() {
        if (deepLinkArg == null || web == null || !webShowing) return;
        final String arg = deepLinkArg;
        ui.post(() -> {
            try {
                web.evaluateJavascript("(function(){try{return (typeof window.UPCAST_DEEP_LINK==='function')&&window.UPCAST_DEEP_LINK(" + arg + ")?'ok':'no';}catch(e){return 'err';}})()", value -> {
                    if (deepLinkArg == null || !deepLinkArg.equals(arg)) return;  // a newer link took over
                    if (value != null && value.indexOf("ok") >= 0) { deepLinkArg = null; return; }
                    if (++deepLinkTries > 30) { deepLinkArg = null; return; }     // the page never came up
                    ui.postDelayed(this::deliverDeepLink, 1000);
                });
            } catch (Exception e) {
                deepLinkArg = null;
            }
        });
    }

    // The saved server is not answering: the libraries are merged anyway, so any server found can
    // host the receiver. The picker shows only when none answers.
    void connectAny() {
        message("Finding Upcast servers on your network...");
        new Thread(() -> {
            final List<String[]> servers = discover(2500);
            List<String> ips = new ArrayList<>();
            for (String[] sv : servers) ips.add(sv[0]);
            final String best = servers.isEmpty() ? null : newest(fetchVersions(ips), null);
            ui.post(() -> {
                if (servers.isEmpty()) { renderPicker(servers); return; }
                for (String[] sv : servers) if (sv[0].equals(best)) { select(sv[0], sv[1]); return; }
                select(servers.get(0)[0], servers.get(0)[1]);
            });
        }).start();
    }

    // ---------- server picker ----------
    void requestPicker() { ui.post(this::openPicker); }  // from the JS bridge thread
    void openPicker() {
        stopPeerScan();
        webShowing = false;
        setKeepAwake(false);
        message("Finding Upcast servers on your network...");
        new Thread(() -> {
            final List<String[]> servers = discover(2500);
            ui.post(() -> { if (!webShowing) renderPicker(servers); }); // Back during the scan returned to the receiver
        }).start();
    }

    void renderPicker(List<String[]> servers) {
        LinearLayout root = screen();
        root.addView(title("Choose your Upcast server"));
        root.addView(sub(servers.isEmpty()
            ? "None found automatically. Enter the address, or search again."
            : servers.size() + " found on your network"));
        LinearLayout list = new LinearLayout(this);
        list.setOrientation(LinearLayout.VERTICAL);
        boolean[] first = {true};
        for (final String[] sv : servers) {
            String label = (sv[1].isEmpty() ? sv[0] : sv[1]) + "     " + sv[0] + ":" + PORT
                + (sv[0].equals(curIp) && web != null ? "     (connected)" : "");
            Button b = row(label);
            b.setOnClickListener(v -> select(sv[0], sv[1]));
            list.addView(b);
            if (first[0]) { b.requestFocus(); first[0] = false; }
        }
        Button manual = row("Enter address manually");
        manual.setOnClickListener(v -> renderManual());
        list.addView(manual);
        Button rescan = row("Search again");
        rescan.setOnClickListener(v -> openPicker());
        list.addView(rescan);
        if (first[0]) manual.requestFocus();
        ScrollView sc = new ScrollView(this);
        sc.addView(list);
        root.addView(sc);
        setContentView(root);
    }

    void renderManual() {
        LinearLayout root = screen();
        root.addView(title("Enter server address"));
        root.addView(sub("The server's IP or hostname (port " + PORT + ")"));
        final EditText in = new EditText(this);
        in.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_URI);
        in.setHint("192.168.1.50");
        in.setTextColor(Color.WHITE);
        in.setHintTextColor(0xff6b7280);
        in.setTextSize(TypedValue.COMPLEX_UNIT_SP, 22);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(-1, -2);
        lp.topMargin = dp(18);
        root.addView(in, lp);
        Button go = row("Connect");
        go.setOnClickListener(v -> { String h = in.getText().toString().trim(); if (!h.isEmpty()) select(h, h); });
        root.addView(go);
        Button back = row("Back");
        back.setOnClickListener(v -> openPicker());
        root.addView(back);
        setContentView(root);
        in.requestFocus();
    }

    void select(String ip, String name) {
        getSharedPreferences(PREFS, MODE_PRIVATE).edit().putString(K_IP, ip).putString(K_NAME, name).apply();
        loadReceiver(ip, name);
    }

    // ---------- discovery (UDP multicast probe) ----------
    List<String[]> discover(int ms) {
        Map<String, String> found = new LinkedHashMap<>();
        WifiManager wm = (WifiManager) getApplicationContext().getSystemService(Context.WIFI_SERVICE);
        WifiManager.MulticastLock lock = null;
        MulticastSocket sock = null;
        try {
            if (wm != null) { lock = wm.createMulticastLock("upcast"); lock.setReferenceCounted(false); lock.acquire(); }
            sock = new MulticastSocket();
            sock.setSoTimeout(400);
            byte[] probe = "{\"event\":\"probe\"}".getBytes();
            InetAddress grp = InetAddress.getByName(GROUP);
            DatagramPacket out = new DatagramPacket(probe, probe.length, grp, PORT);
            sock.send(out);
            long end = System.currentTimeMillis() + ms;
            byte[] buf = new byte[2048];
            while (System.currentTimeMillis() < end) {
                try {
                    DatagramPacket r = new DatagramPacket(buf, buf.length);
                    sock.receive(r);
                    String body = new String(r.getData(), 0, r.getLength()).trim();
                    JSONObject j = new JSONObject(body);
                    if ("probeResponse".equals(j.optString("event"))) {
                        found.put(r.getAddress().getHostAddress(), j.optString("name", ""));
                    }
                } catch (java.net.SocketTimeoutException te) {
                    try { sock.send(out); } catch (Exception ignore) {}
                } catch (Exception ignore) {}
            }
        } catch (Exception e) {
            // fall through: empty -> manual entry
        } finally {
            if (sock != null) try { sock.close(); } catch (Exception ignore) {}
            if (lock != null) try { lock.release(); } catch (Exception ignore) {}
        }
        List<String[]> res = new ArrayList<>();
        for (Map.Entry<String, String> e : found.entrySet()) res.add(new String[]{e.getKey(), e.getValue()});
        return res;
    }

    // ---------- reachability ----------
    interface Cb { void run(boolean ok); }
    void checkReachable(final String ip, final Cb cb) {
        new Thread(() -> {
            boolean ok = false;
            HttpURLConnection c = null;
            try {
                c = (HttpURLConnection) new URL("http://" + ip + ":" + PORT + "/status?keystoneId=receiver&keystoneVersion=2").openConnection();
                c.setConnectTimeout(1800);
                c.setReadTimeout(1800);
                ok = c.getResponseCode() > 0;
            } catch (Exception e) {
                ok = false;
            } finally {
                if (c != null) c.disconnect();
            }
            final boolean f = ok;
            ui.post(() -> cb.run(f));
        }).start();
    }

    // ---------- receiver webview ----------
    void loadReceiver(String ip, String name) {
        setKeepAwake(false); // a freshly loaded receiver plays nothing yet
        curName = (name == null || name.isEmpty()) ? ip : name;
        curIp = ip;
        if (web == null) {
            web = new WebView(this);
            WebSettings s = web.getSettings();
            s.setJavaScriptEnabled(true);
            s.setDomStorageEnabled(true);
            s.setMediaPlaybackRequiresUserGesture(false);
            s.setUseWideViewPort(true);
            s.setLoadWithOverviewMode(true);
            // Speed: honour the server's Cache-Control so art (a month-long immutable
            // header) is kept in the WebView's on-disk HTTP cache across reloads, and enable the
            // database API that backs the receiver's IndexedDB persistent art cache. WebView is
            // already GPU-accelerated by default, so no layer-type override is needed.
            s.setCacheMode(WebSettings.LOAD_DEFAULT);
            s.setDatabaseEnabled(true);
            web.setWebViewClient(new WebViewClient());
            web.setBackgroundColor(Color.BLACK);
            // Expose window.UpcastApp.downloadUpdate() so the receiver's Settings can download +
            // install the latest APK ONTO this device (feature-detected, so the button only shows
            // on an app that has this bridge).
            web.addJavascriptInterface(new AppBridge(this), "UpcastApp");
        }
        setContentView(web);
        webShowing = true;
        startPeerScan();
        web.requestFocus(View.FOCUS_DOWN);
        // Report our own versionName as ?apkv= so the receiver's Settings tab can flag an
        // outdated app (it compares this to the server's UPCAST_APK_VER).
        String apkv = "";
        try { apkv = getPackageManager().getPackageInfo(getPackageName(), 0).versionName; } catch (Exception e) {}
        web.loadUrl("http://" + ip + ":" + PORT + "/mock-receiver?app=1&host=" + Uri.encode(curName)
            + "&apkv=" + Uri.encode(apkv == null ? "" : apkv));
        toast("Connected to " + curName + "   (MENU to switch)");
        deliverDeepLink(); // a link that arrived before the receiver existed
    }

    void backToReceiver() {
        setContentView(web);
        webShowing = true;
        web.requestFocus(View.FOCUS_DOWN);
        startPeerScan();
    }

    // ---------- screen: kept on only while a video plays ----------
    // The receiver calls window.UpcastApp.keepAwake(true) when its player starts playing and
    // renews it while playback lasts (every 30s), and keepAwake(false) when it pauses, ends or
    // leaves the player. The hold is a LEASE: without a renewal for AWAKE_LEASE_MS it lapses on its
    // own, so a stalled or reloaded page can never pin the screen on again.
    static final long AWAKE_LEASE_MS = 90_000;
    final Runnable releaseAwake = () -> getWindow().clearFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON);
    void setKeepAwake(final boolean on) {
        ui.post(() -> {
            ui.removeCallbacks(releaseAwake);
            if (on) {
                getWindow().addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON);
                ui.postDelayed(releaseAwake, AWAKE_LEASE_MS);
            } else {
                releaseAwake.run();
            }
        });
    }

    // ---------- update: download the latest APK onto THIS device ----------
    // Called from the receiver via window.UpcastApp.downloadUpdate() (see AppBridge). Gets the newest
    // app (Updates: GitHub, or a server) into app storage on a background thread, then opens the
    // system package installer via UpdateProvider (a content:// URI - the installer rejects file://
    // on API 24+). This downloads AND installs in one press instead of only dropping a notification.
    // A background Thread + lambdas are used (no BroadcastReceiver): a nested receiver class trips
    // build-tools 34's r8 internal NPE, but a top-level provider + lambda runnables dex cleanly.
    long versionCode() {
        try { return getPackageManager().getPackageInfo(getPackageName(), 0).versionCode; } catch (Exception e) { return 0; }
    }
    void requestDownloadUpdate() { ui.post(() -> doDownloadUpdate()); }
    void doDownloadUpdate() {
        toast("Downloading update...");
        new Thread(() -> {
            File dir = getExternalFilesDir(Environment.DIRECTORY_DOWNLOADS);
            if (dir == null) { ui.post(() -> toast("No storage for update")); return; }
            File out = new File(dir, "upcast-tv.apk");
            updates.askGithub();
            String failed = "nothing newer than this app was found";
            for (String url : updates.sources()) {
                try {
                    download(url, out);
                    ui.post(() -> promptInstall(out));
                    return;
                } catch (Exception e) {   // the next place may still have it
                    failed = Uri.parse(url).getHost() + ": " + e.getMessage();
                    android.util.Log.w("Upcast", "no update from " + url, e);
                }
            }
            final String why = failed;
            ui.post(() -> toast("Update failed: " + why));
        }).start();
    }
    static void download(String url, File out) throws IOException {
        HttpURLConnection cn = (HttpURLConnection) new URL(url).openConnection();
        try {
            cn.setConnectTimeout(15000); cn.setReadTimeout(60000);
            if (cn.getResponseCode() != 200) throw new IOException("HTTP " + cn.getResponseCode());
            try (InputStream in = cn.getInputStream(); FileOutputStream fo = new FileOutputStream(out)) {
                byte[] buf = new byte[65536]; int n;
                while ((n = in.read(buf)) > 0) fo.write(buf, 0, n);
            }
        } finally {
            cn.disconnect();
        }
    }
    // Launch the system installer for the downloaded APK. On O+ the app must first hold the
    // per-app "install unknown apps" permission; if it does not, send the user to that toggle
    // once (they press update again after granting it).
    void promptInstall(File apk) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O && !getPackageManager().canRequestPackageInstalls()) {
            toast("Allow Upcast to install apps, then update again");
            try {
                startActivity(new Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                    Uri.parse("package:" + getPackageName())).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK));
            } catch (Exception e) { toast("Enable 'install unknown apps' for Upcast in Settings"); }
            return;
        }
        try {
            Uri uri = Uri.parse("content://" + getPackageName() + ".updates/" + apk.getName());
            Intent i = new Intent(Intent.ACTION_VIEW);
            i.setDataAndType(uri, "application/vnd.android.package-archive");
            i.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION | Intent.FLAG_ACTIVITY_NEW_TASK);
            startActivity(i);
        } catch (Exception e) { toast("Install failed: " + e.getMessage()); }
    }

    // ---------- remote keys ----------
    private static String jsKey(int code) {
        switch (code) {
            case KeyEvent.KEYCODE_DPAD_UP: return "ArrowUp";
            case KeyEvent.KEYCODE_DPAD_DOWN: return "ArrowDown";
            case KeyEvent.KEYCODE_DPAD_LEFT: return "ArrowLeft";
            case KeyEvent.KEYCODE_DPAD_RIGHT: return "ArrowRight";
            case KeyEvent.KEYCODE_DPAD_CENTER:
            case KeyEvent.KEYCODE_ENTER: return "Enter";
            case KeyEvent.KEYCODE_BACK: return "Backspace";
            case KeyEvent.KEYCODE_MEDIA_PLAY_PAUSE: return "MediaPlayPause";
            case KeyEvent.KEYCODE_MEDIA_NEXT: return "MediaTrackNext";
            case KeyEvent.KEYCODE_MEDIA_PREVIOUS: return "MediaTrackPrevious";
            case KeyEvent.KEYCODE_MEDIA_FAST_FORWARD: return "MediaFastForward";
            case KeyEvent.KEYCODE_MEDIA_REWIND: return "MediaRewind";
        }
        return null;
    }
    private static int jsKeyCode(String k) {
        if ("ArrowUp".equals(k)) return 38; if ("ArrowDown".equals(k)) return 40;
        if ("ArrowLeft".equals(k)) return 37; if ("ArrowRight".equals(k)) return 39;
        if ("Enter".equals(k)) return 13; if ("Backspace".equals(k)) return 8;
        return 0;
    }

    @Override public boolean dispatchKeyEvent(KeyEvent e) {
        if (e.getAction() == KeyEvent.ACTION_DOWN && e.getKeyCode() == KeyEvent.KEYCODE_MENU) {
            openPicker();  // MENU switches servers from anywhere
            return true;
        }
        // Back on the picker, opened over a running receiver (MENU or Settings > Switch server),
        // returns to it unchanged instead of closing the app.
        if (!webShowing && web != null && e.getKeyCode() == KeyEvent.KEYCODE_BACK) {
            if (e.getAction() == KeyEvent.ACTION_UP) backToReceiver();
            return true;
        }
        if (webShowing && e.getAction() == KeyEvent.ACTION_DOWN && web != null) {
            String key = jsKey(e.getKeyCode());
            if (key != null) {
                int kc = jsKeyCode(key);
                web.evaluateJavascript("(function(){try{document.dispatchEvent(new KeyboardEvent('keydown',{key:'"
                    + key + "',keyCode:" + kc + ",which:" + kc + ",bubbles:true,cancelable:true}));}catch(e){}})();", null);
                return true;
            }
        }
        return super.dispatchKeyEvent(e); // picker screens use native D-pad focus
    }

    // ---------- tiny view helpers (no XML) ----------
    LinearLayout screen() {
        LinearLayout r = new LinearLayout(this);
        r.setOrientation(LinearLayout.VERTICAL);
        r.setBackgroundColor(0xff0a0c11);
        int p = dp(44);
        r.setPadding(p, p, p, p);
        return r;
    }
    TextView title(String t) {
        TextView v = new TextView(this);
        v.setText(t); v.setTextColor(0xffeef1f7);
        v.setTextSize(TypedValue.COMPLEX_UNIT_SP, 30);
        v.setTypeface(v.getTypeface(), android.graphics.Typeface.BOLD);
        return v;
    }
    TextView sub(String t) {
        TextView v = new TextView(this);
        v.setText(t); v.setTextColor(0xff98a1b4);
        v.setTextSize(TypedValue.COMPLEX_UNIT_SP, 16);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(-2, -2);
        lp.topMargin = dp(6); lp.bottomMargin = dp(20); v.setLayoutParams(lp);
        return v;
    }
    Button row(String t) {
        Button b = new Button(this);
        b.setText(t); b.setAllCaps(false);
        b.setTextColor(0xffeef1f7);
        b.setTextSize(TypedValue.COMPLEX_UNIT_SP, 19);
        b.setGravity(android.view.Gravity.CENTER_VERTICAL | android.view.Gravity.START);
        b.setPadding(dp(22), dp(20), dp(22), dp(20));
        GradientDrawable g = new GradientDrawable();
        g.setColor(0xff171b25); g.setCornerRadius(dp(14));
        g.setStroke(dp(1), 0xff232838);
        b.setBackground(g);
        b.setStateListAnimator(null);
        b.setOnFocusChangeListener((v, f) -> {
            GradientDrawable gg = new GradientDrawable();
            gg.setCornerRadius(dp(14));
            if (f) { gg.setColor(0xffff8a1e); b.setTextColor(0xff160a00); }
            else { gg.setColor(0xff171b25); gg.setStroke(dp(1), 0xff232838); b.setTextColor(0xffeef1f7); }
            b.setBackground(gg);
        });
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(-1, -2);
        lp.bottomMargin = dp(12); b.setLayoutParams(lp);
        return b;
    }
    void message(String t) {
        LinearLayout r = screen();
        r.setGravity(android.view.Gravity.CENTER);
        TextView v = new TextView(this);
        v.setText(t); v.setTextColor(0xff98a1b4);
        v.setTextSize(TypedValue.COMPLEX_UNIT_SP, 18);
        r.addView(v);
        setContentView(r);
    }
    void toast(String t) { Toast.makeText(this, t, Toast.LENGTH_SHORT).show(); }
    int dp(int v) { return (int) (v * getResources().getDisplayMetrics().density); }
}
