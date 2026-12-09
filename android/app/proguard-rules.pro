# pidux — R8/ProGuard rules
#
# OkHttp, Compose and DataStore ship their own consumer rules; these cover
# what R8 cannot see statically.

# ── kotlinx.serialization ────────────────────────────────────────────────
# @Serializable models get generated $$serializer classes; the plugin wires
# them statically, but annotation lookup and enum name-based serializers
# still need these (kotlinx' official Android setup).
-keepattributes *Annotation*, InnerClasses
-dontnote kotlinx.serialization.**

-keepclassmembers class kotlinx.serialization.json.** {
    *** Companion;
}
-keepclasseswithmembers class kotlinx.serialization.json.** {
    kotlinx.serialization.KSerializer serializer(...);
}
-keep,includedescriptorclasses class dev.pidux.**$$serializer { *; }
-keepclassmembers class dev.pidux.** {
    *** Companion;
}
-keepclasseswithmembers class dev.pidux.** {
    kotlinx.serialization.KSerializer serializer(...);
}

# Enums serialize by name — R8 must not rename the values.
-keepclassmembers enum * {
    public static **[] values();
    public static ** valueOf(java.lang.String);
}

# ── platform reflection we rely on ──────────────────────────────────────
# Foreground service + receivers are instantiated by name from the manifest;
# AAPT keeps them, but shrinkResources can strip resources referenced only
# from code Compose resolves dynamically.
-keep class dev.pidux.svc.** { *; }

# Markwon loads plugins via lambdas only — nothing to keep — but its commonmark
# node classes are walked reflectively by the AST parser.
-keep class org.commonmark.** { *; }
