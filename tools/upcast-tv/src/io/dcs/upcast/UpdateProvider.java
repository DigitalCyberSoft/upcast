package io.dcs.upcast;

import android.content.ContentProvider;
import android.content.ContentValues;
import android.database.Cursor;
import android.net.Uri;
import android.os.Environment;
import android.os.ParcelFileDescriptor;

import java.io.File;
import java.io.FileNotFoundException;

// Minimal content provider that hands the freshly downloaded APK to the system package installer
// as a content:// URI. The installer rejects file:// URIs on API 24+, and this app builds without
// gradle/androidx so there is no FileProvider to lean on. It serves ONLY the update file from the
// app's own external files dir (read-only). TOP-LEVEL class on purpose: build-tools 34's r8 (8.2.2)
// throws an internal NPE dexing a nested class compiled by this JDK (same reason AppBridge is top-level).
public class UpdateProvider extends ContentProvider {
    @Override public boolean onCreate() { return true; }

    @Override public ParcelFileDescriptor openFile(Uri uri, String mode) throws FileNotFoundException {
        String name = uri.getLastPathSegment();
        if (name == null || name.contains("/") || name.contains("..")) throw new FileNotFoundException("bad path");
        File dir = getContext().getExternalFilesDir(Environment.DIRECTORY_DOWNLOADS);
        if (dir == null) throw new FileNotFoundException("no storage");
        return ParcelFileDescriptor.open(new File(dir, name), ParcelFileDescriptor.MODE_READ_ONLY);
    }

    @Override public String getType(Uri uri) { return "application/vnd.android.package-archive"; }
    @Override public Cursor query(Uri uri, String[] proj, String sel, String[] args, String sort) { return null; }
    @Override public Uri insert(Uri uri, ContentValues values) { return null; }
    @Override public int delete(Uri uri, String sel, String[] args) { return 0; }
    @Override public int update(Uri uri, ContentValues values, String sel, String[] args) { return 0; }
}
