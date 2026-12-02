# Answers Argus's "Allow it?" question on this machine's screen with Yes,
# for as long as it runs. For CI only: screen sharing asks whoever is signed
# in at the console, and on a runner that is the runner's own account, with
# nobody there to click. Run it in the console's session; a box in another
# session is not visible from here.
# It stops after Seconds, or as soon as StopFile exists.
param([int]$Seconds = 3600, [string]$StopFile = '')

Add-Type @'
using System;
using System.Runtime.InteropServices;
public static class ArgusAsk {
    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    public static extern IntPtr FindWindow(string cls, string title);
    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    public static extern IntPtr FindWindowEx(IntPtr parent, IntPtr after, string cls, string title);
    [DllImport("user32.dll")]
    public static extern IntPtr SendMessage(IntPtr w, uint msg, IntPtr wp, IntPtr lp);
}
'@

$BM_CLICK = 0xF5
$answered = 0
$until = (Get-Date).AddSeconds($Seconds)
"answer-ask: in session $((Get-Process -Id $PID).SessionId)"
while ((Get-Date) -lt $until -and -not ($StopFile -and (Test-Path $StopFile))) {
    $box = [ArgusAsk]::FindWindow('#32770', 'Argus')
    if ($box -ne [IntPtr]::Zero) {
        $yes = [ArgusAsk]::FindWindowEx($box, [IntPtr]::Zero, 'Button', '&Yes')
        if ($yes -ne [IntPtr]::Zero) {
            [void][ArgusAsk]::SendMessage($yes, $BM_CLICK, [IntPtr]::Zero, [IntPtr]::Zero)
            $answered++
            "answer-ask: said yes ($answered)"
        }
    }
    Start-Sleep -Milliseconds 250
}
