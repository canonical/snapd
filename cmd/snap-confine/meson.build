snap_confine_source = [
  'cookie-support.c',
  'cookie-support.h',
  'mount-support-nvidia.c',
  'mount-support-nvidia.h',
  'mount-support.c',
  'mount-support.h',
  'ns-support.c',
  'ns-support.h',
  'group-policy.c',
  'group-policy.h',
  'seccomp-support-ext.c',
  'seccomp-support-ext.h',
  'seccomp-support.c',
  'seccomp-support.h',
  'snap-confine-args.c',
  'snap-confine-args.h',
  'snap-confine-invocation.c',
  'snap-confine-invocation.h',
  'snap-confine.c',
  'udev-support.c',
  'udev-support.h',
  'user-support.c',
  'user-support.h',
]

if libselinux.found()
  snap_confine_source += [
    'selinux-support.c',
    'selinux-support.h',
  ]
endif

executable(
  'snap-confine',
  snap_confine_source,
  install : true,
  install_dir : snapd_libexecdir,
  c_args : [
    '-DLIBEXECDIR="@0@"'.format(get_option('prefix') / snapd_libexecdir),
    '-DNATIVE_LIBDIR="@0@"'.format(get_option('prefix') / get_option('libdir')),
  ],
  link_with : [
    snap_confine_private,
  ],
  include_directories : configuration_inc,
  dependencies : [
    libdl,
    libcap,
    libudev,
    libselinux,
  ]
)

if glib.found()
  unit_tests = executable(
    'snap-confine-tests',
    'cookie-support-test.c',
    'mount-support-test.c',
    'ns-support-test.c',
    'seccomp-support-test.c',
    'snap-confine-args-test.c',
    'snap-confine-invocation-test.c',
    'udev-support-test.c',
    'group-policy-test.c',
    link_with : [
      snap_confine_private,
      snap_confine_private_test_support,
    ],
    include_directories : configuration_inc,
    c_args : [
        '-DLIBEXECDIR="@0@"'.format(get_option('prefix') / snapd_libexecdir),
        '-DNATIVE_LIBDIR="@0@"'.format(get_option('prefix') / get_option('libdir')),
    ],
    dependencies : [
      glib,
      libdl,
      libudev,
    ]
  )

  test('snap-confine', unit_tests, suite : 'c')
endif

# Make a directory not writable makes "meson dist" break. Maybe
# we should fix it upstream. For now, we just optionally make it writable.
if get_option('set-perms')
  void_mode = '--x--x--x'
else
  void_mode = 'rwx--x--x'
endif

install_emptydir(
  snapdstatedir / 'void',
  install_mode : void_mode,
)

install_data(
  'snap-confine.caps',
  'snap-confine.v2-only.caps',
  install_dir : snapd_libexecdir,
)

if get_option('apparmor').enabled() or (libapparmor.found() and get_option('apparmor').auto())
  cfg = configuration_data({
    'LIBEXECDIR': get_option('prefix') / snapd_libexecdir,
    'VERBATIM_LIBEXECDIR_SNAP_CONFINE': '@VERBATIM_LIBEXECDIR_SNAP_CONFINE@',
  })
  configure_file(
    input : 'snap-confine.apparmor.in',
    output : '@0@.snap-confine'.format((get_option('prefix') / snapd_libexecdir).substring(1).replace('/', '.')),
    configuration : cfg,
    install : true,
    install_dir : get_option('apparmorconfigdir'),
  )
endif

if rst2man.found()
  custom_target(
    'snap-confine.8',
    output : 'snap-confine.8',
    input : 'snap-confine.rst',
    capture : true,
    install : true,
    install_dir : get_option('mandir') / 'man8',
    command : [
      rst2man, '@INPUT@',
    ]
  )
endif

