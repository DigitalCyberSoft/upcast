package io.dcs.upcast;

import android.content.SharedPreferences;

import org.json.JSONObject;

import java.io.InputStream;
import java.net.HttpURLConnection;
import java.net.URL;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

// Which newer app there is, and where. The app comes from GitHub: the release named "tv-app" holds
// upcast-tv.json {versionCode, versionName} and upcast-tv.apk. The servers on the network offer the
// one they were built with, which is used when it is newer than GitHub's, or when GitHub does not
// answer. Whoever builds the app with a key of their own changes GITHUB too: a TV refuses an update
// that is signed with another key.
public class Updates {
    static final String GITHUB = "https://github.com/DigitalCyberSoft/upcast/releases/download/tv-app/";
    static final String GITHUB_APK = GITHUB + "upcast-tv.apk";
    static final String K_GITHUB = "github_app";   // what GitHub said last, and when it was asked
    static final long ASK_MS = 24 * 3600_000L, RETRY_MS = 3600_000L;

    private final SharedPreferences prefs;
    private final long installed;
    private final Map<String, JSONObject> offers = new LinkedHashMap<>();   // address of the apk -> {code, name}
    private long nextAsk;

    Updates(SharedPreferences prefs, long installed) {
        this.prefs = prefs;
        this.installed = installed;
        try {
            JSONObject g = new JSONObject(prefs.getString(K_GITHUB, "{}"));
            offer(GITHUB_APK, g.optLong("code"), g.optString("name"));
            // A clock that was set back must not keep the next question away for longer than usual.
            nextAsk = Math.min(g.optLong("next"), System.currentTimeMillis() + ASK_MS);
        } catch (Exception e) {
            nextAsk = 0;
        }
    }

    synchronized void offer(String apk, long code, String name) {
        if (code <= 0) { offers.remove(apk); return; }
        try { offers.put(apk, new JSONObject().put("code", code).put("name", name)); } catch (Exception e) { offers.remove(apk); }
    }

    // Once a day, and an hour later when GitHub did not answer. Not on the UI thread.
    void askGithubIfDue() {
        synchronized (this) {
            if (System.currentTimeMillis() < nextAsk) return;
            nextAsk = System.currentTimeMillis() + RETRY_MS;   // also keeps a second thread from asking too
        }
        askGithub();
    }

    void askGithub() {
        HttpURLConnection c = null;
        try {
            c = (HttpURLConnection) new URL(GITHUB + "upcast-tv.json").openConnection();
            c.setConnectTimeout(5000);
            c.setReadTimeout(5000);
            c.setUseCaches(false);
            if (c.getResponseCode() != 200) return;   // what it said before still holds
            byte[] buf = new byte[4096]; int n, tot = 0;
            try (InputStream in = c.getInputStream()) {
                while (tot < buf.length && (n = in.read(buf, tot, buf.length - tot)) > 0) tot += n;
            }
            JSONObject j = new JSONObject(new String(buf, 0, tot, "UTF-8"));
            long code = j.getLong("versionCode"), next = System.currentTimeMillis() + ASK_MS;
            String name = j.getString("versionName");
            offer(GITHUB_APK, code, name);
            synchronized (this) { nextAsk = next; }
            prefs.edit().putString(K_GITHUB, new JSONObject().put("code", code).put("name", name).put("next", next).toString()).apply();
        } catch (Exception e) {
            android.util.Log.i("Upcast", "GitHub did not say which app is the newest: " + e);
        } finally {
            if (c != null) c.disconnect();
        }
    }

    // Where to get the app, best first: the newest, and GitHub before a server with the same one.
    // Never an older app than this one, which Android would refuse.
    synchronized List<String> sources() {
        List<String> out = new ArrayList<>();
        for (String apk : offers.keySet()) if (code(apk) >= installed) out.add(apk);
        Collections.sort(out, (a, b) -> code(a) != code(b) ? Long.compare(code(b), code(a)) : Boolean.compare(b.equals(GITHUB_APK), a.equals(GITHUB_APK)));
        return out;
    }

    private long code(String apk) { return offers.get(apk).optLong("code"); }

    // For the Settings page: {name, newer, from}, or "" while nobody has offered an app.
    synchronized String newest() {
        List<String> from = sources();
        if (from.isEmpty()) return "";
        try {
            return new JSONObject().put("name", offers.get(from.get(0)).optString("name")).put("newer", code(from.get(0)) > installed)
                .put("from", from.get(0).equals(GITHUB_APK) ? "GitHub" : "server").toString();
        } catch (Exception e) {
            return "";
        }
    }
}
