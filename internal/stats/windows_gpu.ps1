$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)

# DXGI_ADAPTER_DESC1 supplies the LUID used by the WDDM counter instances.
Add-Type -TypeDefinition @'
using System;
using System.Collections.Generic;
using System.Runtime.InteropServices;

public static class OpDXGI {
    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    struct Desc {
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 128)] public string Description;
        public uint VendorId, DeviceId, SubSysId, Revision;
        public UIntPtr DedicatedVideoMemory, DedicatedSystemMemory, SharedSystemMemory;
        public uint LowPart, HighPart, Flags;
    }
    public class Adapter {
        public string Luid, Model;
        public uint Vendor;
        public ulong Dedicated, Shared;
    }

    [DllImport("dxgi.dll")]
    static extern int CreateDXGIFactory1(ref Guid iid, out IntPtr factory);
    delegate int EnumAdapters1(IntPtr factory, uint index, out IntPtr adapter);
    delegate int GetDesc1(IntPtr adapter, out Desc desc);

    static Delegate Method(IntPtr obj, int slot, Type type) {
        IntPtr address = Marshal.ReadIntPtr(Marshal.ReadIntPtr(obj), slot * IntPtr.Size);
        return Marshal.GetDelegateForFunctionPointer(address, type);
    }

    public static List<Adapter> Enumerate() {
        var result = new List<Adapter>();
        Guid iid = new Guid("770aae78-f26f-4dba-a829-253c83d1b387"); // IDXGIFactory1
        IntPtr factory;
        Marshal.ThrowExceptionForHR(CreateDXGIFactory1(ref iid, out factory));
        try {
            var next = (EnumAdapters1)Method(factory, 12, typeof(EnumAdapters1));
            for (uint i = 0; ; i++) {
                IntPtr adapter;
                int hr = next(factory, i, out adapter);
                if (hr == unchecked((int)0x887A0002)) break; // DXGI_ERROR_NOT_FOUND
                Marshal.ThrowExceptionForHR(hr);
                try {
                    var describe = (GetDesc1)Method(adapter, 10, typeof(GetDesc1));
                    Desc d;
                    if (describe(adapter, out d) < 0 || (d.Flags & 2) != 0) continue; // SOFTWARE
                    result.Add(new Adapter {
                        Luid = String.Format("0x{0:x8}_0x{1:x8}", d.HighPart, d.LowPart),
                        Vendor = d.VendorId, Model = d.Description.Trim(),
                        Dedicated = d.DedicatedVideoMemory.ToUInt64() + d.DedicatedSystemMemory.ToUInt64(),
                        Shared = d.SharedSystemMemory.ToUInt64()
                    });
                } finally { Marshal.Release(adapter); }
            }
        } finally { Marshal.Release(factory); }
        return result;
    }
}
'@

# Request raw counters by CIM class so localized performance counter names
# don't affect lookup. The two classes can be unavailable independently.
while ($null -ne [Console]::In.ReadLine()) {
    $sample = @{ Adapters = @([OpDXGI]::Enumerate()) }
    try {
        $sample.Memory = @(foreach ($m in Get-CimInstance Win32_PerfRawData_GPUPerformanceCounters_GPUAdapterMemory) {
            @{ Name = $m.Name; Dedicated = $m.DedicatedUsage; Shared = $m.SharedUsage }
        })
    } catch { }
    $engines = @()
    try {
        $engines = @(foreach ($e in Get-CimInstance Win32_PerfRawData_GPUPerformanceCounters_GPUEngine) {
            @{ Name = $e.Name; Running = $e.RunningTime; Timestamp = $e.Timestamp_Sys100NS }
        })
    } catch { }
    # Keep each JSON line below the interop scanner's 1 MiB limit. Drop
    # excessive engine sets as a unit so a partial sum never looks idle.
    # The adapter record always terminates the response.
    if ($engines.Count -le 32768) {
        for ($i = 0; $i -lt $engines.Count; $i += 1024) {
            $last = [Math]::Min($i + 1024, $engines.Count) - 1
            $batch = @{ Engines = $engines[$i..$last] }
            [Console]::Out.WriteLine((ConvertTo-Json -InputObject $batch -Depth 3 -Compress))
        }
    }
    [Console]::Out.WriteLine((ConvertTo-Json -InputObject $sample -Depth 3 -Compress))
    [Console]::Out.Flush()
}
