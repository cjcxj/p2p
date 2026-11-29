package com.example.p2pdemo

import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Shapes
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.Immutable
import androidx.compose.runtime.staticCompositionLocalOf
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.unit.dp
import androidx.compose.foundation.shape.RoundedCornerShape

@Immutable
data class MeshExtendedColors(
    val success: Color,
    val successContainer: Color,
    val onSuccessContainer: Color,
    val warning: Color,
    val warningContainer: Color,
    val onWarningContainer: Color,
    val cardBorder: Color,
    val heroStart: Color,
    val heroEnd: Color,
    val terminalBg: Color,
    val terminalText: Color,
)

private val LightExtended = MeshExtendedColors(
    success = Color(0xFF0D8A62),
    successContainer = Color(0xFFD9F7EB),
    onSuccessContainer = Color(0xFF06402D),
    warning = Color(0xFFD97706),
    warningContainer = Color(0xFFFEF3C7),
    onWarningContainer = Color(0xFF78350F),
    cardBorder = Color(0xFFDDE5EE),
    heroStart = Color(0xFF0F3D34),
    heroEnd = Color(0xFF145349),
    terminalBg = Color(0xFF10161D),
    terminalText = Color(0xFFE2E8F0),
)

private val DarkExtended = MeshExtendedColors(
    success = Color(0xFF34D399),
    successContainer = Color(0xFF0D382B),
    onSuccessContainer = Color(0xFFA7F3D0),
    warning = Color(0xFFFBBF24),
    warningContainer = Color(0xFF3F2B07),
    onWarningContainer = Color(0xFFFDE68A),
    cardBorder = Color(0xFF23303E),
    heroStart = Color(0xFF102A26),
    heroEnd = Color(0xFF132232),
    terminalBg = Color(0xFF090D12),
    terminalText = Color(0xFFD8E2EE),
)

val LocalMeshColors = staticCompositionLocalOf { LightExtended }

private val LightScheme = lightColorScheme(
    primary = Color(0xFF0B7A5C),
    onPrimary = Color(0xFFFFFFFF),
    primaryContainer = Color(0xFFD3F4E7),
    onPrimaryContainer = Color(0xFF053829),
    secondary = Color(0xFF1E5B94),
    onSecondary = Color(0xFFFFFFFF),
    secondaryContainer = Color(0xFFD8E9FA),
    onSecondaryContainer = Color(0xFF0E3255),
    tertiary = Color(0xFF9A5B13),
    background = Color(0xFFF3F6FA),
    onBackground = Color(0xFF111827),
    surface = Color(0xFFFFFFFF),
    onSurface = Color(0xFF111827),
    surfaceVariant = Color(0xFFE9EFF6),
    onSurfaceVariant = Color(0xFF526173),
    outline = Color(0xFFBFCBD9),
    outlineVariant = Color(0xFFDDE5EE),
    error = Color(0xFFDC2626),
    errorContainer = Color(0xFFFEE2E2),
    onErrorContainer = Color(0xFF7F1D1D),
)

private val DarkScheme = darkColorScheme(
    primary = Color(0xFF3ED598),
    onPrimary = Color(0xFF04291C),
    primaryContainer = Color(0xFF0F4031),
    onPrimaryContainer = Color(0xFFB5F7DA),
    secondary = Color(0xFF74B9FF),
    onSecondary = Color(0xFF092847),
    secondaryContainer = Color(0xFF163859),
    onSecondaryContainer = Color(0xFFCDE5FF),
    tertiary = Color(0xFFF5B963),
    background = Color(0xFF0B1016),
    onBackground = Color(0xFFE6EDF5),
    surface = Color(0xFF131B24),
    onSurface = Color(0xFFE6EDF5),
    surfaceVariant = Color(0xFF1C2633),
    onSurfaceVariant = Color(0xFF94A3B8),
    outline = Color(0xFF334155),
    outlineVariant = Color(0xFF23303E),
    error = Color(0xFFF87171),
    errorContainer = Color(0xFF451616),
    onErrorContainer = Color(0xFFFECACA),
)

private val AppShapes = Shapes(
    extraSmall = RoundedCornerShape(8.dp),
    small = RoundedCornerShape(10.dp),
    medium = RoundedCornerShape(16.dp),
    large = RoundedCornerShape(22.dp),
    extraLarge = RoundedCornerShape(28.dp),
)

@Composable
fun MeshTheme(content: @Composable () -> Unit) {
    val dark = isSystemInDarkTheme()
    val colors = if (dark) DarkExtended else LightExtended
    CompositionLocalProvider(LocalMeshColors provides colors) {
        MaterialTheme(
            colorScheme = if (dark) DarkScheme else LightScheme,
            shapes = AppShapes,
            content = content,
        )
    }
}
