package io.dcs.upcast;

import android.webkit.JavascriptInterface;

// JS bridge exposed to the receiver WebView as window.UpcastApp. The receiver's Settings
// feature-detects this (window.UpcastApp.downloadUpdate) to show a "download onto this device"
// button, and its player calls keepAwake while a video plays. Kept as a TOP-LEVEL class on purpose: build-tools 34's r8 (8.2.2) throws an internal
// NPE dexing a nested class compiled by this JDK, so MainActivity holds no inner classes.
public class AppBridge {
    private final MainActivity act;
    AppBridge(MainActivity act) { this.act = act; }
    @JavascriptInterface public void downloadUpdate() { act.requestDownloadUpdate(); }
    // The newest app there is, for Settings (Updates.newest): {name, newer, from}, "" when unknown.
    @JavascriptInterface public String newestApp() { return act.updates.newest(); }
    // Hold the screen on while the receiver's player plays (a lease it renews; see
    // MainActivity.setKeepAwake). Feature-detected by the receiver: older apps lack it.
    @JavascriptInterface public void keepAwake(boolean on) { act.setKeepAwake(on); }
    // Every Upcast server the app's LAN probe heard, as a JSON array of {ip,name,port}. The
    // receiver merges their libraries into one view (receiver-patch.js loadLibrary).
    @JavascriptInterface public String servers() { return act.serversJson(); }
    // Settings > Switch server: reopen the server picker (the MENU key does the same).
    @JavascriptInterface public void switchServer() { act.requestPicker(); }
    // The page's own settings (layout, quality, subtitles, per-show choices, resume points), kept
    // here because the browser keeps them per server address and this app changes servers. The page
    // decides what is in it: a JSON object, "" when nothing was ever saved.
    @JavascriptInterface public String prefs() { return act.pagePrefs(); }
    @JavascriptInterface public void savePrefs(String json) { act.savePagePrefs(json); }
}
