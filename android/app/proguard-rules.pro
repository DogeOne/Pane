# Gson reads field names, nested types and generic arguments at runtime.
-keepattributes Signature,InnerClasses,EnclosingMethod,*Annotation*
-keep,allowoptimization class dev.pane.app.api.** { *; }
-keep,allowoptimization class dev.pane.app.data.** { *; }
-keep,allowoptimization class dev.pane.app.protocol.** { *; }
-keep,allowoptimization class dev.pane.app.lan.** { *; }
-keep class com.google.gson.reflect.TypeToken { *; }
-keep class * extends com.google.gson.reflect.TypeToken { *; }

# Room derives the implementation class name from the database class.
-keep class dev.pane.app.data.PaneDatabase* { *; }
-keep class dev.pane.app.data.**_Impl { *; }

# Provider registrations reference algorithms, factories and services by name.
-keep class org.bouncycastle.** { *; }
# Native libwebrtc looks up observers and callbacks through JNI.
-keep class org.webrtc.** { *; }
# Optional desktop JDK providers are unavailable on Android.
-dontwarn javax.naming.**
-dontwarn java.beans.**

# Supplement the libraries' consumer rules for platform detection and resources.
-keep class okhttp3.internal.platform.** { *; }
-keepnames class okhttp3.internal.publicsuffix.PublicSuffixDatabase
-keepnames class okio.**
-keep class androidx.media3.** { public <init>(...); }
-keep class androidx.camera.** implements androidx.camera.core.CameraXConfig$Provider { *; }
-keep class androidx.camera.** extends android.app.Service { *; }
-keep class com.google.zxing.** implements com.google.zxing.Reader { *; }
-keep class androidx.biometric.** extends androidx.fragment.app.Fragment { *; }

# Preserve Kotlin metadata, ServiceLoader providers and atomic field updaters.
-keep class kotlin.Metadata { *; }
-keep class * implements kotlinx.coroutines.internal.MainDispatcherFactory { *; }
-keep class * implements kotlinx.coroutines.CoroutineExceptionHandler { *; }
-keepclassmembers class kotlinx.coroutines.** { volatile <fields>; }
