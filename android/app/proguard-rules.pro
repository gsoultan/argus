# R8 / ProGuard keep rules for the release build. See build.gradle.kts.
#
# Argus's agent is Go, bound into this app by gomobile (libs/argus.aar). The
# whole app is a thin Kotlin shell over that bridge. gomobile's generated
# bindings and its runtime reach Java from native code by exact class and
# method name through JNI, so R8 must not rename or strip any of them — doing
# so breaks the bridge the app is built on. These rules keep that surface and
# let R8 obfuscate everything else.

# The gomobile runtime: go.Seq, go.Universe, go.LoadJNI. Bound by name from JNI.
-keep class go.** { *; }

# The agent's bindings and the reverse-binding interfaces the app implements
# (mobile.Mobile, mobile.Agent, mobile.Device, mobile.Installer, mobile.Logger,
# mobile.Removed, ...). The Go side resolves these by name.
-keep class mobile.** { *; }

# JNI binds native methods by name; their names must survive.
-keepclasseswithmembernames class * {
    native <methods>;
}

# The app's own classes the agent calls back into as gomobile proxies
# (DeviceBridge implements mobile.Device, the installer implements
# mobile.Installer). Keep their members so reverse-binding dispatch lands on
# the right methods after obfuscation.
-keep class * implements mobile.Device { *; }
-keep class * implements mobile.Installer { *; }
-keep class * implements mobile.Logger { *; }

# ZXing's embedded scanner ships its own consumer rules in its AAR; nothing
# more is needed for the camera code reader.
